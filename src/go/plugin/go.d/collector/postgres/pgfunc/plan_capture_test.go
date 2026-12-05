// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var captureAt = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

const captureRound = 5 * time.Minute

// captureJoinID is the charted identity of stmtJoin and pgsmCaptureStatement.
var captureJoinID = CaptureStatement{
	DatabaseOID: 16384,
	RoleOID:     10,
	QueryID:     -42,
}

// charted gives a provider row the pg_stat_statements identity of a charted statement.
func charted(stmt providerStatement, id CaptureStatement) providerStatement {
	stmt.statementDBID = new(int(id.DatabaseOID))
	stmt.queryID = new(id.QueryID)
	return stmt
}

// The arrays are unnested one by one: PostgreSQL accepts the multi-array unnest only unqualified.
const captureByIdentityPattern = `JOIN ROWS FROM \(pg_catalog\.unnest\(\$3::pg_catalog\.text\[\]\), ` +
	`pg_catalog\.unnest\(\$4::pg_catalog\.text\[\]\), pg_catalog\.unnest\(\$5::pg_catalog\.text\[\]\)\) ` +
	`AS k\(dbid, userid, queryid\)`

// expectCaptureStatements scripts the read of the due statements by identity.
func (pt *planTest) expectCaptureStatements(due []CaptureStatement, found ...providerStatement) {
	var dbids, roles, queryIDs []string
	for _, id := range due {
		dbids = append(dbids, strconv.FormatUint(uint64(id.DatabaseOID), 10))
		roles = append(roles, strconv.FormatUint(uint64(id.RoleOID), 10))
		queryIDs = append(queryIDs, strconv.FormatInt(id.QueryID, 10))
	}
	pt.expectStatementRead(captureByIdentityPattern, dbids, roles, queryIDs).
		WillReturnRows(statementRows(found...)).RowsWillBeClosed()
}

// expectGenericCapture scripts a capture read from pg_stat_statements.
func (pt *planTest) expectGenericCapture(due []CaptureStatement, found ...providerStatement) {
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgssSource, pgssColumns111)
	pt.expectCaptureStatements(due, found...)
	pt.mock.ExpectRollback()
}

// capturePlan is one plan ID of a capture plans read.
type capturePlan struct {
	olderCalls int64 // pg_stat_monitor calls in earlier retained buckets
	id         string
	calls      int64
	totalTime  float64
	seen       time.Time
	text       string
	withText   bool // the read returns the text: the plan ID is not known yet
	textBytes  int  // the recorded text size, len(text) when 0
}

func capturePlanRows(kind recordedPlanKind, plans ...capturePlan) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"planid", "calls", "total_time", "seen", "latest_calls", "plan_text", "text_bytes", "verified"})
	if len(plans) == 0 {
		return rows.AddRow(nil, nil, nil, nil, nil, nil, nil, true)
	}
	for _, p := range plans {
		var text driver.Value
		if p.withText {
			text = p.text
		}
		size := p.textBytes
		if size == 0 {
			size = len(p.text)
		}
		var latestCalls driver.Value
		if kind == recordedPlansPgStatMonitor {
			latestCalls = p.calls - p.olderCalls
		}
		rows.AddRow(p.id, p.calls, p.totalTime, p.seen, latestCalls, text, size, true)
	}
	return rows
}

const (
	pgsmCapturePlansPattern = `FROM "public"\."pg_stat_monitor" s\s+WHERE s\.cmd_type <> 0 AND s\.planid IS NOT NULL ` +
		`AND s\.dbid = \$3 AND s\.userid = \$4 AND s\.queryid = \$5 AND s\.toplevel\s+\) b GROUP BY b\.planid, b\.seen`
	auroraCapturePlansPattern = `FROM pg_catalog\.aurora_stat_plans\(true\) a\s+WHERE a\.plan_type::pg_catalog\.text = ` +
		`ANY \(ARRAY\['estimate', 'actual'\]\) AND a\.dbid = \$3 AND a\.userid = \$4\s+AND a\.queryid = \$5 AND a\.toplevel\s+GROUP BY a\.planid`
)

func (pt *planTest) expectCapturePlans(
	kind recordedPlanKind,
	id CaptureStatement,
	known []string,
	plans ...capturePlan,
) {
	sourcePattern := pgsmCapturePlansPattern
	if kind == recordedPlansAurora {
		sourcePattern = auroraCapturePlansPattern
	}
	pt.mock.ExpectQuery(planStatementReadVerificationPattern+
		`.*CASE WHEN p\.planid <> ALL \(\$6::pg_catalog\.text\[\]\) THEN p\.plan_text END.*`+sourcePattern+
		`.*\) p ON verified\.ok\s+ORDER BY p\.total_time DESC NULLS LAST, p\.planid`).
		WithArgs(planProviderExtensionOID, planProviderViewOID, id.DatabaseOID, id.RoleOID, id.QueryID, known).
		WillReturnRows(capturePlanRows(kind, plans...)).RowsWillBeClosed()
}

// expectPgsmCapture scripts the listing and any recorded plans for one pg_stat_monitor statement.
func (pt *planTest) expectPgsmCapture(stmt providerStatement, known []string, plans ...capturePlan) {
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
	pt.mock.ExpectQuery(`pg_stat_monitor\.pgsm_query_max_len`).
		WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("8192"))
	pt.expectCaptureStatements([]CaptureStatement{captureJoinID}, stmt)
	if stmt.recordedPlans > 0 {
		pt.expectCapturePlans(recordedPlansPgStatMonitor, captureJoinID, known, plans...)
	}
	pt.mock.ExpectRollback()
}

// newTestCapture returns a plan capture over the scripted router of pt.
func newTestCapture(pt *planTest) *PlanCapture {
	return &PlanCapture{
		router: pt.router,
		states: make(map[statementIdentity]*captureState),
	}
}

// eventLog collects the events of capture rounds.
type eventLog struct {
	events  []PlanEvent
	failing bool
}

var errJournalDown = errors.New("journal down")

func (l *eventLog) write(ev PlanEvent) error {
	if l.failing {
		return errJournalDown
	}
	l.events = append(l.events, ev)
	return nil
}

// run runs one round and returns its outcome and the events it wrote.
func (l *eventLog) run(
	t *testing.T,
	capture *PlanCapture,
	now time.Time,
	stmts ...CaptureStatement,
) (CaptureRound, []PlanEvent) {
	t.Helper()
	l.events = nil
	round, err := capture.Round(context.Background(), now, stmts, l.write)
	require.NoError(t, err)
	return round, l.events
}

func TestNewPlanCapture(t *testing.T) {
	tests := map[string]struct {
		history  bool
		disabled bool
		planAll  bool
		want     bool
	}{
		"history off":                 {},
		"history on":                  {history: true, want: true},
		"query plan disabled":         {history: true, disabled: true},
		"history on, all statements":  {history: true, planAll: true, want: true},
		"history off, all statements": {planAll: true},
		"history off, disabled":       {disabled: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var cfg Config
			cfg.Functions.QueryPlan.History = tc.history
			cfg.Functions.QueryPlan.Disabled = tc.disabled
			cfg.Functions.QueryPlan.PlanAllStatements = tc.planAll
			capture := NewPlanCapture(testDeps{}, cfg)
			assert.Equal(t, tc.want, capture != nil)
		})
	}
}

func genericJoinPlan(t *testing.T, fixture string) (plan, fingerprint string) {
	t.Helper()
	parsed, err := parseExplainJSON([]byte(fixture))
	require.NoError(t, err)
	return renderPlanText(parsed.root), planFingerprint(planRows(parsed.root))
}

func genericEvent(now time.Time, event, plan, fingerprint, previous string) PlanEvent {
	verb := "in use"
	was := ""
	if event == PlanEventChanged {
		verb = "changed to"
		was = ", was " + previous
	}
	return PlanEvent{
		Time:                now,
		Database:            "shop",
		User:                "app",
		QueryID:             -42,
		Event:               event,
		Source:              PlanSourceGeneric,
		Fingerprint:         fingerprint,
		PreviousFingerprint: previous,
		Plan:                plan,
		Statement:           *stmtJoin.text,
		Message: fmt.Sprintf("Generic plan %s Limit (fingerprint %s%s) for query ID -42 in database shop as app",
			verb, fingerprint, was),
	}
}

func TestPlanCapture_GenericEvents(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.conn.params = "2"
	join := pt.conn.plan
	merge := strings.Replace(join, `"Node Type": "Hash Join"`, `"Node Type": "Merge Join"`, 1)
	joinPlan, joinFP := genericJoinPlan(t, join)
	mergePlan, mergeFP := genericJoinPlan(t, merge)
	require.NotEqual(t, joinFP, mergeFP)

	capture := newTestCapture(pt)
	var log eventLog
	stmt := charted(stmtJoin, captureJoinID)
	due := []CaptureStatement{captureJoinID}

	changedAt := captureAt.Add(2 * captureRound)
	confirmedAt := changedAt.Add(planConfirmInterval)
	// Rounds depend on the previous ones: they run in order.
	steps := []struct {
		name string
		at   time.Time
		plan string
		want []PlanEvent
	}{
		{
			name: "the first plan",
			at:   captureAt,
			plan: join,
			want: []PlanEvent{genericEvent(captureAt, PlanEventObserved, joinPlan, joinFP, "")},
		},
		{
			name: "the same plan",
			at:   captureAt.Add(captureRound),
			plan: join,
		},
		{
			name: "another plan",
			at:   changedAt,
			plan: merge,
			want: []PlanEvent{genericEvent(changedAt, PlanEventChanged, mergePlan, mergeFP, joinFP)},
		},
		{
			name: "back to a plan with an event less than a day old",
			at:   changedAt.Add(captureRound),
			plan: join,
		},
		{
			name: "again a plan with an event less than a day old",
			at:   changedAt.Add(2 * captureRound),
			plan: merge,
		},
		{
			name: "a round less than a day after its event",
			at:   confirmedAt.Add(-captureRound),
			plan: merge,
		},
		{
			name: "a day after its event",
			at:   confirmedAt,
			plan: merge,
			want: []PlanEvent{genericEvent(confirmedAt, PlanEventObserved, mergePlan, mergeFP, "")},
		},
		{
			name: "back to a plan whose event is more than a day old",
			at:   confirmedAt.Add(captureRound),
			plan: join,
			want: []PlanEvent{genericEvent(confirmedAt.Add(captureRound), PlanEventChanged, joinPlan, joinFP, mergeFP)},
		},
	}
	for _, s := range steps {
		pt.conn.plan = s.plan
		pt.expectGenericCapture(due, stmt)
		round, events := log.run(t, capture, s.at, captureJoinID)
		assert.Equal(t, CaptureRound{}, round, s.name)
		assert.Equal(t, s.want, events, s.name)
	}
	assert.Equal(t, slices.Repeat([]string{"shop"}, len(steps)), pt.databases)
}

func TestPlanCapture_GenericWriteFailure(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.conn.params = "2"
	plan, fingerprint := genericJoinPlan(t, pt.conn.plan)
	capture := newTestCapture(pt)
	stmt := charted(stmtJoin, captureJoinID)
	due := []CaptureStatement{captureJoinID}

	log := eventLog{
		failing: true,
	}
	pt.expectGenericCapture(due, stmt)
	round, events := log.run(t, capture, captureAt, captureJoinID)
	assert.Equal(t, CaptureRound{}, round, "a lost event is not a statement failure")
	assert.Empty(t, events)

	// The next round writes the event again.
	log.failing = false
	next := captureAt.Add(captureRound)
	pt.expectGenericCapture(due, stmt)
	round, events = log.run(t, capture, next, captureJoinID)
	assert.Equal(t, CaptureRound{}, round)
	assert.Equal(t, []PlanEvent{genericEvent(next, PlanEventObserved, plan, fingerprint, "")}, events)
}

func TestPlanCapture_GenericWriteFailureThenAnotherPlan(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.conn.params = "2"
	join := pt.conn.plan
	merge := strings.Replace(join, `"Node Type": "Hash Join"`, `"Node Type": "Merge Join"`, 1)
	joinPlan, joinFP := genericJoinPlan(t, join)
	mergePlan, mergeFP := genericJoinPlan(t, merge)
	capture := newTestCapture(pt)
	stmt := charted(stmtJoin, captureJoinID)
	due := []CaptureStatement{captureJoinID}

	// A refused event is decided again the next round its plan is in use, from the plans in use by then.
	steps := []struct {
		name    string
		at      time.Time
		plan    string
		failing bool
		want    []PlanEvent
	}{
		{
			name:    "the journal refuses the event",
			at:      captureAt,
			plan:    join,
			failing: true,
		},
		{
			name: "another plan replaces it",
			at:   captureAt.Add(captureRound),
			plan: merge,
			want: []PlanEvent{genericEvent(captureAt.Add(captureRound), PlanEventChanged, mergePlan, mergeFP, joinFP)},
		},
		{
			name: "back to the plan whose event was refused",
			at:   captureAt.Add(2 * captureRound),
			plan: join,
			want: []PlanEvent{genericEvent(captureAt.Add(2*captureRound), PlanEventChanged, joinPlan, joinFP, mergeFP)},
		},
	}
	var log eventLog
	for _, s := range steps {
		pt.conn.plan = s.plan
		log.failing = s.failing
		pt.expectGenericCapture(due, stmt)
		round, events := log.run(t, capture, s.at, captureJoinID)
		assert.Equal(t, CaptureRound{}, round, s.name)
		assert.Equal(t, s.want, events, s.name)
	}
}

func TestPlanCapture_PlannerRefusalWaitsADay(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.conn.params = "2"
	// The text passes the local check, but the rewritten plan locks rows.
	pt.conn.plan = `[{"Plan":{"Node Type":"LockRows"}}]`
	stmt := charted(stmtJoin, captureJoinID)
	capture := newTestCapture(pt)
	var log eventLog

	pt.expectGenericCapture([]CaptureStatement{captureJoinID}, stmt)
	round, events := log.run(t, capture, captureAt, captureJoinID)
	assert.Equal(t, CaptureRound{
		Failed: map[int]int{400: 1},
	}, round)
	assert.Empty(t, events)
	require.Len(t, pt.databases, 1)

	// No statistics read for a day: the mock fails on any query.
	at := captureAt
	for range captureRoundsPerDay {
		at = at.Add(captureRound)
		round, events = log.run(t, capture, at, captureJoinID)
		assert.Equal(t, CaptureRound{}, round)
		assert.Empty(t, events)
	}
	pt.expectGenericCapture([]CaptureStatement{captureJoinID}, stmt)
	round, _ = log.run(t, capture, at.Add(captureRound), captureJoinID)
	assert.Equal(t, CaptureRound{
		Failed: map[int]int{400: 1},
	}, round)
}

func TestPlanCapture_FailureBackoff(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.conn.params = "2"
	plan, fingerprint := genericJoinPlan(t, pt.conn.plan)
	pt.connectErr = errors.New("connection refused")
	capture := newTestCapture(pt)
	var log eventLog
	stmt := charted(stmtJoin, captureJoinID)
	due := []CaptureStatement{captureJoinID}

	// A failed statement waits 1, then 2 rounds; a success resets the wait.
	attempts := map[int]bool{0: true, 2: true, 5: true, 6: true}
	for i := range 7 {
		at := captureAt.Add(time.Duration(i) * captureRound)
		if i == 5 {
			pt.connectErr = nil
		}
		if attempts[i] {
			pt.expectGenericCapture(due, stmt)
		}
		round, events := log.run(t, capture, at, captureJoinID)
		switch {
		case i == 0 || i == 2:
			assert.Equal(t, CaptureRound{
				Failed: map[int]int{500: 1},
			}, round, "round %d", i)
			assert.Empty(t, events, "round %d", i)
		case i == 5:
			assert.Equal(t, CaptureRound{}, round, "round %d", i)
			assert.Equal(t, []PlanEvent{genericEvent(at, PlanEventObserved, plan, fingerprint, "")}, events)
		default:
			assert.Equal(t, CaptureRound{}, round, "round %d", i)
			assert.Empty(t, events, "round %d", i)
		}
	}
}

func TestPlanCapture_StatementLeavesTheCharts(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.conn.params = "2"
	plan, fingerprint := genericJoinPlan(t, pt.conn.plan)
	capture := newTestCapture(pt)
	var log eventLog
	stmt := charted(stmtJoin, captureJoinID)
	due := []CaptureStatement{captureJoinID}

	pt.expectGenericCapture(due, stmt)
	_, events := log.run(t, capture, captureAt, captureJoinID)
	assert.Len(t, events, 1)

	_, events = log.run(t, capture, captureAt.Add(captureRound))
	assert.Empty(t, events)

	// Back in the charts within a day of its event, the plan has no new one.
	pt.expectGenericCapture(due, stmt)
	_, events = log.run(t, capture, captureAt.Add(2*captureRound), captureJoinID)
	assert.Empty(t, events)

	// Out of the charts a day after its event, the statement is forgotten.
	_, events = log.run(t, capture, captureAt.Add(planConfirmInterval))
	assert.Empty(t, events)
	assert.Empty(t, capture.states)

	back := captureAt.Add(planConfirmInterval + captureRound)
	pt.expectGenericCapture(due, stmt)
	_, events = log.run(t, capture, back, captureJoinID)
	assert.Equal(t, []PlanEvent{genericEvent(back, PlanEventObserved, plan, fingerprint, "")}, events)
}

func TestPlanCapture_RecordedStatementLeavesTheCharts(t *testing.T) {
	pt := newPlanTest(t, Config{})
	capture := newTestCapture(pt)
	var log eventLog
	stmt := pgsmCaptureStatement()

	pt.expectPgsmCapture(stmt, []string{},
		capturePlan{id: "7", calls: 10, totalTime: 50, seen: seenAt, text: captureIndexOnly, withText: true})
	_, events := log.run(t, capture, captureAt, captureJoinID)
	assert.Equal(t, []PlanEvent{
		recordedEvent(captureAt, PlanSourcePgStatMonitor, PlanEventObserved, captureIndexOnly, "", "7", 10, 50),
	}, events)

	_, events = log.run(t, capture, captureAt.Add(captureRound))
	assert.Empty(t, events)

	// Back in the charts, the plans are read again with their text, and the plan's event is less than a day old.
	pt.expectPgsmCapture(stmt, []string{},
		capturePlan{id: "7", calls: 12, totalTime: 60, seen: seenAt, text: captureIndexOnly, withText: true})
	_, events = log.run(t, capture, captureAt.Add(2*captureRound), captureJoinID)
	assert.Empty(t, events)
}

func TestPlanCapture_StatementNotInTheView(t *testing.T) {
	pt := newPlanTest(t, Config{})
	capture := newTestCapture(pt)
	var log eventLog

	pt.expectGenericCapture([]CaptureStatement{captureJoinID})
	round, events := log.run(t, capture, captureAt, captureJoinID)
	assert.Equal(t, CaptureRound{}, round)
	assert.Empty(t, events)
	assert.Empty(t, pt.databases)
}

func TestPlanCapture_Skipped(t *testing.T) {
	t.Run("no spare plan connection", func(t *testing.T) {
		pt := newPlanTest(t, Config{})
		pt.router = newRouter(
			testDeps{
				db:          pt.db,
				planAllowed: func() bool { return false },
			},
			Config{
				Timeout: time.Second,
			},
		)
		var log eventLog
		round, events := log.run(t, newTestCapture(pt), captureAt, captureJoinID)
		assert.Equal(t, CaptureRound{
			Skipped: "the metrics connection is reserved",
		}, round)
		assert.Empty(t, events)
	})
	t.Run("only the metrics connection is available", func(t *testing.T) {
		pt := newPlanTest(t, Config{})
		pt.router = newRouter(testDeps{
			db:           pt.db,
			usingMetrics: true,
		}, Config{
			Timeout: time.Second,
		})
		var log eventLog
		round, events := log.run(t, newTestCapture(pt), captureAt, captureJoinID)
		assert.Equal(t, CaptureRound{
			Skipped: "the metrics connection is reserved",
		}, round)
		assert.Empty(t, events)
	})
	t.Run("the metrics connection becomes reserved while planning", func(t *testing.T) {
		pt := newPlanTest(t, Config{})
		pt.conn.params = "2"
		plan, fingerprint := genericJoinPlan(t, pt.conn.plan)
		allowed := true
		deps := pt.router.deps.(testDeps)
		deps.planAllowed = func() bool { return allowed }
		pt.router.deps = deps
		pt.conn.afterBegin = func(context.Context) { allowed = false }
		capture := newTestCapture(pt)
		var log eventLog
		stmt := charted(stmtJoin, captureJoinID)
		due := []CaptureStatement{captureJoinID}

		pt.expectGenericCapture(due, stmt)
		round, events := log.run(t, capture, captureAt, captureJoinID)
		assert.Equal(t, CaptureRound{
			Skipped: "the metrics connection is reserved",
		}, round, "the round stops, and the statement has no failure")
		assert.Empty(t, events)

		// The statement does not wait: the next round plans it.
		allowed, pt.conn.afterBegin = true, nil
		next := captureAt.Add(captureRound)
		pt.expectGenericCapture(due, stmt)
		round, events = log.run(t, capture, next, captureJoinID)
		assert.Equal(t, CaptureRound{}, round)
		assert.Equal(t, []PlanEvent{genericEvent(next, PlanEventObserved, plan, fingerprint, "")}, events)
	})
	t.Run("the statistics view fails", func(t *testing.T) {
		pt := newPlanTest(t, Config{})
		expectSafeReadTransaction(pt.mock)
		pt.mock.ExpectQuery(`server_version_num`).WillReturnError(errors.New("boom"))
		pt.mock.ExpectRollback()
		capture := newTestCapture(pt)
		round, err := capture.Round(
			context.Background(),
			captureAt,
			[]CaptureStatement{captureJoinID},
			(&eventLog{}).write,
		)
		assert.Equal(t, CaptureRound{}, round)
		assert.ErrorContains(t, err, "opening the statistics view")
	})
}

const (
	captureIndexOnly = `Aggregate
  ->  Index Only Scan using p3_orders_customer on p3_orders
        Index Cond: (customer = 700)`
	captureIndexOnlyOther = `Aggregate
  ->  Index Only Scan using p3_orders_customer on p3_orders
        Index Cond: (customer = 12)`
	captureSeqScan = `Aggregate
  ->  Seq Scan on p3_orders
        Filter: (customer = 700)`
	captureBitmap = `Aggregate
  ->  Bitmap Heap Scan on p3_orders
        Recheck Cond: (customer = 700)
        ->  Bitmap Index Scan on p3_orders_customer
              Index Cond: (customer = 700)`
)

func pgsmCaptureStatement() providerStatement {
	return charted(pgsmStatement("SELECT count(*) FROM p3_orders WHERE customer = $1", 2), captureJoinID)
}

func recordedEvent(now time.Time, source, event, text, previous, planID string, calls int64, total float64) PlanEvent {
	fingerprint := planFingerprint(parseTextPlan(text))
	verb, was := "in use", ""
	if event == PlanEventChanged {
		verb, was = "changed to", ", was "+previous
	}
	return PlanEvent{
		Time:                now,
		Database:            "shop",
		User:                "app",
		QueryID:             -42,
		Event:               event,
		Source:              source,
		Fingerprint:         fingerprint,
		PreviousFingerprint: previous,
		EnginePlanID:        planID,
		Plan:                text,
		Statement:           "SELECT count(*) FROM p3_orders WHERE customer = $1",
		HasStats:            true,
		Calls:               calls,
		TotalTime:           total,
		Message: fmt.Sprintf("Recorded plan %s Aggregate (fingerprint %s%s) for query ID -42 in database shop as app",
			verb, fingerprint, was),
	}
}

func TestPlanCapture_PgStatMonitorEvents(t *testing.T) {
	pt := newPlanTest(t, Config{})
	capture := newTestCapture(pt)
	var log eventLog
	stmt := pgsmCaptureStatement()
	indexOnlyFP := planFingerprint(parseTextPlan(captureIndexOnly))
	require.Equal(t, indexOnlyFP, planFingerprint(parseTextPlan(captureIndexOnlyOther)))

	seen := func(n int) time.Time { return seenAt.Add(time.Duration(n) * time.Minute) }
	at := func(n int) time.Time { return captureAt.Add(time.Duration(n) * captureRound) }
	confirm := at(3).Add(planConfirmInterval)

	steps := []struct {
		name  string
		at    time.Time
		known []string
		plans []capturePlan
		want  []PlanEvent
	}{
		{
			name:  "the first read: every recorded plan is recent",
			at:    at(0),
			known: []string{},
			plans: []capturePlan{
				{id: "7", calls: 10, totalTime: 50, seen: seen(0), text: captureIndexOnly, withText: true},
				{id: "8", calls: 2, totalTime: 5, seen: seen(0), text: captureSeqScan, withText: true},
			},
			want: []PlanEvent{
				recordedEvent(at(0), PlanSourcePgStatMonitor, PlanEventObserved, captureIndexOnly, "", "7", 10, 50),
				recordedEvent(at(0), PlanSourcePgStatMonitor, PlanEventObserved, captureSeqScan, "", "8", 2, 5),
			},
		},
		{
			name:  "a plan executed again within a day of its event",
			at:    at(1),
			known: []string{"7", "8"},
			plans: []capturePlan{
				{id: "7", calls: 15, totalTime: 60, seen: seen(5)},
				{id: "8", calls: 2, totalTime: 5, seen: seen(0)},
			},
		},
		{
			name:  "a new plan ID with a known fingerprint",
			at:    at(2),
			known: []string{"7", "8"},
			plans: []capturePlan{
				{id: "7", calls: 15, totalTime: 60, seen: seen(5)},
				{id: "8", calls: 2, totalTime: 5, seen: seen(0)},
				{id: "9", calls: 1, totalTime: 1, seen: seen(10), text: captureIndexOnlyOther, withText: true},
			},
		},
		{
			name:  "a new plan replaces the one in use",
			at:    at(3),
			known: []string{"7", "8", "9"},
			plans: []capturePlan{
				{id: "10", calls: 3, totalTime: 100, seen: seen(15), text: captureBitmap, withText: true},
				{id: "7", calls: 15, totalTime: 60, seen: seen(5)},
				{id: "8", calls: 2, totalTime: 5, seen: seen(0)},
				{id: "9", calls: 1, totalTime: 1, seen: seen(10)},
			},
			want: []PlanEvent{
				recordedEvent(
					at(3),
					PlanSourcePgStatMonitor,
					PlanEventChanged,
					captureBitmap,
					indexOnlyFP,
					"10",
					3,
					100,
				),
			},
		},
		{
			name:  "plans not executed",
			at:    at(4),
			known: []string{"10", "7", "8", "9"},
			plans: []capturePlan{
				{id: "10", calls: 3, totalTime: 100, seen: seen(15)},
				{id: "7", calls: 15, totalTime: 60, seen: seen(5)},
			},
		},
		{
			// Plan 7 has no event for over a day, but it was not executed: no confirmation.
			name:  "the plan in use a day after its event",
			at:    confirm,
			known: []string{"10", "7"},
			plans: []capturePlan{
				{id: "10", calls: 4, totalTime: 110, seen: seen(20)},
				{id: "7", calls: 15, totalTime: 60, seen: seen(5)},
			},
			want: []PlanEvent{
				recordedEvent(confirm, PlanSourcePgStatMonitor, PlanEventObserved, captureBitmap, "", "10", 4, 110),
			},
		},
		{
			name:  "an earlier plan back after its plan IDs left the view",
			at:    confirm.Add(captureRound),
			known: []string{"10", "7"},
			plans: []capturePlan{
				{id: "11", calls: 1, totalTime: 1, seen: seen(25), text: captureSeqScan, withText: true},
				{id: "10", calls: 4, totalTime: 110, seen: seen(20)},
			},
			want: []PlanEvent{
				recordedEvent(confirm.Add(captureRound), PlanSourcePgStatMonitor, PlanEventChanged, captureSeqScan,
					planFingerprint(parseTextPlan(captureBitmap)), "11", 1, 1),
			},
		},
	}
	for _, s := range steps {
		pt.expectPgsmCapture(stmt, s.known, s.plans...)
		round, events := log.run(t, capture, s.at, captureJoinID)
		assert.Equal(t, CaptureRound{}, round, s.name)
		assert.Equal(t, s.want, events, s.name)
	}
	assert.Empty(t, pt.databases, "recorded plans need no plan connection")
}

func TestPlanCapture_RecordedRowLockAfterLocalRefusal(t *testing.T) {
	pt := newPlanTest(t, Config{})
	capture := newTestCapture(pt)
	var log eventLog
	const query = "SELECT id FROM items WHERE id = 1000 FOR UPDATE"
	const plan = "LockRows\n  ->  Index Scan using items_pkey on items\n        Index Cond: (id = 1000)"
	stmt := charted(pgsmStatement(query, 0), captureJoinID)
	pt.expectPgsmCapture(stmt, nil)
	round, events := log.run(t, capture, captureAt, captureJoinID)
	require.Equal(t, map[int]int{400: 1}, round.Failed)
	require.Empty(t, events)

	next := captureAt.Add(captureRound)
	stmt.recordedPlans = 1
	pt.expectPgsmCapture(stmt, []string{}, capturePlan{
		id: "7", calls: 1, totalTime: 1, seen: next, text: plan, withText: true,
	})
	round, events = log.run(t, capture, next, captureJoinID)
	require.Empty(t, round.Failed)
	require.Len(t, events, 1)
	assert.Equal(t, PlanSourcePgStatMonitor, events[0].Source)
	assert.Equal(t, query, events[0].Statement)
	assert.Equal(t, plan, events[0].Plan)
	assert.Empty(t, pt.databases, "a recorded row lock needs no planning connection")
}

func TestPlanCapture_PgStatMonitorCutText(t *testing.T) {
	pt := newPlanTest(t, Config{})
	capture := newTestCapture(pt)
	var log eventLog
	cut := captureBitmap[:len(captureBitmap)-4]

	pt.expectPgsmCapture(
		pgsmCaptureStatement(),
		[]string{},
		capturePlan{
			id:        "7",
			calls:     1,
			totalTime: 2,
			seen:      seenAt,
			text:      cut,
			withText:  true,
			textBytes: pgsmPlanTextLimit,
		},
	)
	_, events := log.run(t, capture, captureAt, captureJoinID)
	require.Len(t, events, 1)
	assert.True(t, events[0].PlanTruncated)
	assert.Equal(t, cut, events[0].Plan)
	// The cut line goes, and so does the last node, which the cut may have reached.
	covered := `Aggregate
  ->  Bitmap Heap Scan on p3_orders
        Recheck Cond: (customer = 700)`
	assert.Equal(t, planFingerprint(parseTextPlan(covered)), events[0].Fingerprint)
}

func TestPlanCapture_AuroraFirstRead(t *testing.T) {
	pt := newPlanTest(t, Config{})
	capture := newTestCapture(pt)
	var log eventLog
	stmt := charted(
		shopStatement(`[16384, 10, -42, true]`, "SELECT count(*) FROM p3_orders WHERE customer = $1"),
		captureJoinID,
	)
	stmt.recordedPlans = 2

	pt.expectVersion("170002")
	pt.expectVerifiedView(pgssSource, pgssColumns111)
	pt.expectAuroraPlans(&auroraPlans{
		canExecute: true,
		setting:    "on",
		columns:    auroraPlanFunctionColumns,
	})
	// The count that selects the source and the subsequent detail lookup cover the same executions.
	pt.expectStatementRead(`aurora_plans AS MATERIALIZED \( SELECT pg_catalog\.json_build_array\(a\.dbid, a\.userid, a\.queryid\).*FROM pg_catalog\.aurora_stat_plans\(false\) a .* AND a\.toplevel GROUP BY 1 \).* `+captureByIdentityPattern+
		`.* WHERE s\.toplevel GROUP BY s\.dbid, s\.userid, s\.queryid`, []string{"16384"}, []string{"10"}, []string{"-42"}).
		WillReturnRows(statementRows(stmt)).RowsWillBeClosed()
	pt.expectCapturePlans(recordedPlansAurora, captureJoinID, []string{},
		capturePlan{
			id:        "1602979607",
			calls:     100,
			totalTime: 900,
			seen:      seenAt,
			text:      captureIndexOnly,
			withText:  true,
		},
		capturePlan{
			id:        "-2054628807",
			calls:     50,
			totalTime: 300,
			seen:      seenAt,
			text:      captureSeqScan,
			withText:  true,
		},
	)
	pt.mock.ExpectRollback()

	// Aurora keeps plans until a reset: the plan with the most time may be one no longer in use. The first read is
	// the baseline.
	_, events := log.run(t, capture, captureAt, captureJoinID)
	assert.Empty(t, events)

	next := captureAt.Add(captureRound)
	pt.expectVersion("170002")
	pt.expectVerifiedView(pgssSource, pgssColumns111)
	pt.expectAuroraPlans(&auroraPlans{
		canExecute: true,
		setting:    "on",
		columns:    auroraPlanFunctionColumns,
	})
	pt.expectCaptureStatements([]CaptureStatement{captureJoinID}, stmt)
	pt.expectCapturePlans(recordedPlansAurora, captureJoinID, []string{"-2054628807", "1602979607"},
		capturePlan{
			id:        "1602979607",
			calls:     100,
			totalTime: 900,
			seen:      seenAt,
		},
		capturePlan{
			id:        "-2054628807",
			calls:     60,
			totalTime: 350,
			seen:      seenAt,
		},
	)
	pt.mock.ExpectRollback()
	_, events = log.run(t, capture, next, captureJoinID)
	assert.Equal(t, []PlanEvent{
		recordedEvent(next, PlanSourceAurora, PlanEventObserved, captureSeqScan, "", "-2054628807", 60, 350),
	}, events)
}

func TestPlanCapture_RecordedEventPlanText(t *testing.T) {
	pt := newPlanTest(t, Config{})
	capture := newTestCapture(pt)
	var log eventLog
	stmt := pgsmCaptureStatement()
	require.Equal(t, planFingerprint(parseTextPlan(captureIndexOnly)), planFingerprint(parseTextPlan(captureIndexOnlyOther)))

	pt.expectPgsmCapture(stmt, []string{},
		capturePlan{id: "7", calls: 10, totalTime: 50, seen: seenAt, text: captureIndexOnly, withText: true})
	_, events := log.run(t, capture, captureAt, captureJoinID)
	require.Len(t, events, 1)

	// A day later, another plan ID with the same fingerprint is in use: the event shows its own text.
	later := captureAt.Add(planConfirmInterval)
	pt.expectPgsmCapture(stmt, []string{"7"},
		capturePlan{id: "7", calls: 10, totalTime: 50, seen: seenAt},
		capturePlan{id: "9", calls: 1, totalTime: 1, seen: seenAt, text: captureIndexOnlyOther, withText: true})
	_, events = log.run(t, capture, later, captureJoinID)
	assert.Equal(t, []PlanEvent{
		recordedEvent(later, PlanSourcePgStatMonitor, PlanEventObserved, captureIndexOnlyOther, "", "9", 11, 51),
	}, events)
}

func TestPlanCapture_DailyEventsAcrossSources(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.conn.params = "1"
	capture := newTestCapture(pt)
	var log eventLog
	stmt := pgsmCaptureStatement()
	plan := capturePlan{id: "7", calls: 10, totalTime: 50, seen: seenAt, text: captureIndexOnly, withText: true}

	pt.expectPgsmCapture(stmt, []string{}, plan)
	_, events := log.run(t, capture, captureAt, captureJoinID)
	require.Len(t, events, 1)
	require.Equal(t, PlanSourcePgStatMonitor, events[0].Source)

	fallback := stmt
	fallback.recordedPlans = 0
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
	pt.mock.ExpectQuery("pg_stat_monitor.pgsm_query_max_len").
		WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("8192"))
	pt.expectCaptureStatements([]CaptureStatement{captureJoinID}, fallback)
	pt.mock.ExpectRollback()
	_, events = log.run(t, capture, captureAt.Add(captureRound), captureJoinID)
	require.Len(t, events, 1)
	require.Equal(t, PlanSourceGeneric, events[0].Source)

	plan.seen = plan.seen.Add(2 * captureRound)
	pt.expectPgsmCapture(stmt, []string{}, plan)
	_, events = log.run(t, capture, captureAt.Add(2*captureRound), captureJoinID)
	assert.Empty(t, events, "the recorded fingerprint already had its daily event")
}

func TestPlanCapture_MultiplePlansInUse(t *testing.T) {
	for _, first := range []string{"existing plan ranks first", "new plan ranks first"} {
		t.Run(first, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			capture := newTestCapture(pt)
			var log eventLog
			stmt := pgsmCaptureStatement()
			a := capturePlan{id: "7", calls: 10, totalTime: 50, seen: seenAt, text: captureIndexOnly, withText: true}
			pt.expectPgsmCapture(stmt, []string{}, a)
			_, events := log.run(t, capture, captureAt, captureJoinID)
			require.Len(t, events, 1)
			require.Equal(t, PlanEventObserved, events[0].Event)

			a.calls++
			a.seen = seenAt.Add(captureRound)
			a.withText = false
			b := capturePlan{id: "8", calls: 1, totalTime: 10, seen: a.seen, text: captureSeqScan, withText: true}
			ordered := []capturePlan{a, b}
			if first == "new plan ranks first" {
				b.totalTime = 100
				ordered = []capturePlan{b, a}
			}
			pt.expectPgsmCapture(stmt, []string{"7"}, ordered...)
			_, events = log.run(t, capture, captureAt.Add(captureRound), captureJoinID)
			require.Len(t, events, 1)
			require.Equal(t, "8", events[0].EnginePlanID)
			assert.Equal(t, PlanEventObserved, events[0].Event)
			assert.Empty(t, events[0].PreviousFingerprint)

			// After a mixed interval, a new single plan still has no unambiguous predecessor.
			third := capturePlan{id: "9", calls: 1, totalTime: 6, seen: a.seen.Add(captureRound), text: captureBitmap, withText: true}
			pt.expectPgsmCapture(stmt, []string{"7", "8"}, third)
			_, events = log.run(t, capture, captureAt.Add(2*captureRound), captureJoinID)
			require.Len(t, events, 1)
			assert.Equal(t, PlanEventObserved, events[0].Event)
			assert.Empty(t, events[0].PreviousFingerprint)
		})
	}
}

func TestPlanCapture_SharedReadTimeout(t *testing.T) {
	pt := newPlanTest(t, Config{Timeout: 250 * time.Millisecond})
	// database/sql discards the canceled connection. Keep the mock driver available for the next round.
	spare, err := pt.db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = spare.Close() })
	capture := newTestCapture(pt)
	var log eventLog
	stmt := pgsmCaptureStatement()
	nextID := CaptureStatement{DatabaseOID: captureJoinID.DatabaseOID, RoleOID: captureJoinID.RoleOID, QueryID: -43}
	next := charted(stmt, nextID)

	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
	pt.mock.ExpectQuery("pg_stat_monitor.pgsm_query_max_len").
		WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("8192"))
	pt.expectCaptureStatements([]CaptureStatement{captureJoinID, nextID}, stmt, next)
	pt.mock.ExpectQuery(planStatementReadVerificationPattern+".*"+pgsmCapturePlansPattern).
		WithArgs(planProviderExtensionOID, planProviderViewOID, captureJoinID.DatabaseOID, captureJoinID.RoleOID, captureJoinID.QueryID, []string{}).
		WillDelayFor(time.Second).
		WillReturnRows(capturePlanRows(recordedPlansPgStatMonitor))
	pt.mock.ExpectRollback()
	// There is no second query expectation: the transaction returns before talking to the driver.
	round, _ := log.run(t, capture, captureAt, captureJoinID, nextID)
	assert.Equal(t, 1, round.Failed[503], "only the first recorded read was attempted")
	// The failed statement waits a round. The unread statement is eligible immediately.
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
	pt.mock.ExpectQuery("pg_stat_monitor.pgsm_query_max_len").
		WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("8192"))
	pt.expectCaptureStatements([]CaptureStatement{nextID}, next)
	pt.expectCapturePlans(recordedPlansPgStatMonitor, nextID, []string{}, capturePlan{
		id: "8", calls: 1, totalTime: 5, seen: seenAt, text: captureSeqScan, withText: true,
	})
	pt.mock.ExpectRollback()
	round, events := log.run(t, capture, captureAt.Add(captureRound), captureJoinID, nextID)
	require.Empty(t, round.Failed)
	require.Len(t, events, 1)
	assert.Equal(t, nextID.QueryID, events[0].QueryID)
}

func TestPlanCapture_BucketActivity(t *testing.T) {
	for _, tt := range []struct {
		name       string
		calls      int64
		olderCalls int64
		wantEvent  bool
	}{
		{name: "latest bucket gains a call as older calls expire", calls: 2, wantEvent: true},
		{name: "late writer adds a call to an older bucket", calls: 52, olderCalls: 51, wantEvent: true},
		{name: "older calls expire without activity", calls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			capture := newTestCapture(pt)
			var log eventLog
			stmt := pgsmCaptureStatement()
			plan := capturePlan{id: "7", calls: 1, totalTime: 5, seen: seenAt, text: captureIndexOnly, withText: true}
			pt.expectPgsmCapture(stmt, []string{}, plan)
			_, events := log.run(t, capture, captureAt, captureJoinID)
			require.Len(t, events, 1)

			// Just before daily confirmation, the latest bucket has one call and an older one has 50.
			latest := captureAt.Add(planConfirmInterval - captureRound - 10*time.Second)
			plan = capturePlan{id: "7", calls: 51, olderCalls: 50, totalTime: 500, seen: latest}
			pt.expectPgsmCapture(stmt, []string{"7"}, plan)
			_, events = log.run(t, capture, captureAt.Add(planConfirmInterval-captureRound), captureJoinID)
			require.Empty(t, events)

			plan.calls, plan.olderCalls = tt.calls, tt.olderCalls
			pt.expectPgsmCapture(stmt, []string{"7"}, plan)
			_, events = log.run(t, capture, captureAt.Add(planConfirmInterval), captureJoinID)
			if !tt.wantEvent {
				require.Empty(t, events)
				return
			}
			require.Len(t, events, 1)
			assert.Equal(t, PlanEventObserved, events[0].Event)
			assert.Equal(t, tt.calls, events[0].Calls)
		})
	}
}
