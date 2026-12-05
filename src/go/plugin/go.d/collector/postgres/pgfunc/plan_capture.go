// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// Plan history events.
const (
	PlanEventObserved = "observed" // a plan in use, first seen or confirmed
	PlanEventChanged  = "changed"  // a plan in use that replaced another
)

// Plan sources of plan history events. Fingerprints compare only within one source.
const (
	PlanSourceGeneric       = "generic"
	PlanSourcePgStatMonitor = "pg_stat_monitor"
	PlanSourceAurora        = "aurora"
)

// Limits of one plan history event.
const (
	maxEventPlanBytes      = 64 << 10
	maxEventStatementBytes = 16 << 10
)

// skippedReserved says why a round stops: the collector cannot spare a connection besides the metrics one.
const skippedReserved = "the metrics connection is reserved"

// planConfirmInterval bounds the events of a statement's plan: at most one per interval, so events stay bounded by the
// distinct plans a statement uses in a day even when plans alternate. A plan still in use gets an event again after
// it, so that every plan in use within the history's retention has an event.
const planConfirmInterval = 24 * time.Hour

// Capture rounds follow the collector's statement ranking, every 5 minutes. A statement that fails waits a doubling
// number of rounds, up to a day; one that Netdata does not explain waits a day.
const (
	captureRoundsPerDay = 24 * 60 / 5
)

// CaptureStatement is a charted statement, by the pg_stat_statements identity of its charts.
type CaptureStatement struct {
	DatabaseOID uint32
	RoleOID     uint32
	QueryID     int64
}

// PlanEvent is one plan history event: a plan a statement used, when capture first saw it, saw it replace another
// or confirmed it.
type PlanEvent struct {
	Time                time.Time
	Job                 string
	Database            string
	User                string
	QueryID             int64
	Event               string
	Source              string
	Fingerprint         string
	PreviousFingerprint string
	EnginePlanID        string
	// PlanTruncated reports that Plan misses the end of the plan: the provider cut the recorded text, or the event
	// limit did.
	PlanTruncated bool
	Plan          string
	Statement     string
	// Recorded plans carry the provider's statistics for the plans with this fingerprint.
	HasStats  bool
	Calls     int64
	TotalTime float64 // milliseconds
	Message   string
	// MonotonicUsec is the boot-time clock in microseconds when the event was written.
	MonotonicUsec int64
}

// CaptureRound is the outcome of one capture round.
type CaptureRound struct {
	// Skipped says why the round did not run, "" when it ran.
	Skipped string
	// Failed counts the statements whose capture failed this round, by response status.
	Failed map[int]int
}

// PlanCapture records the plans of the charted statements of one job, for plan history. One goroutine runs its
// rounds.
type PlanCapture struct {
	router *router
	states map[statementIdentity]*captureState
}

// NewPlanCapture returns the plan capture of a job, or nil when the job's configuration leaves it off.
func NewPlanCapture(deps Deps, cfg Config) *PlanCapture {
	if q := cfg.Functions.QueryPlan; !q.History || q.Disabled {
		return nil
	}
	return &PlanCapture{
		router: newRouter(deps, cfg),
		states: make(map[statementIdentity]*captureState),
	}
}

// captureState is what capture remembers about one statement between rounds. A statement out of the charts keeps
// its last comparison and recent event times while an event younger than planConfirmInterval holds back another. A
// statement back in the charts gets no event its plans already had.
type captureState struct {
	source string // the plan source this state belongs to

	failures int // consecutive failed rounds
	skip     int // rounds to skip before the next attempt

	written    map[planEventKey]time.Time // journal events within the confirmation interval
	lastSingle string                     // sole fingerprint in the previous nonempty interval, empty if there were several

	// Recorded plans.
	plans map[string]capturedPlanState // by engine plan ID, as the last read returned them; nil before the first
	texts map[string]capturedPlanText  // by fingerprint of the plans last read, the text of a plan with it
}

type planEventKey struct {
	source, fingerprint string
}

// observe advances the comparison once for the whole nonempty interval. A mixed interval has no sole plan.
func (st *captureState) observe(single string) (event, previous string) {
	previous = st.lastSingle
	st.lastSingle = single
	if previous != "" && single != "" && previous != single {
		return PlanEventChanged, previous
	}
	return PlanEventObserved, ""
}

// resetReads discards retry and provider state when the source changes or a statement leaves the charts.
func (st *captureState) resetReads() {
	st.failures, st.skip = 0, 0
	st.plans, st.texts = nil, nil
}

type capturedPlanState struct {
	fingerprint string
	activity    planActivity
}

// planActivity holds one provider snapshot for an engine plan ID.
type planActivity struct {
	calls       int64
	latestCalls int64 // calls in pg_stat_monitor's newest bucket
	seen        time.Time
}

func (a planActivity) advancedSince(previous planActivity) bool {
	// The retained total includes late writes to an older bucket. It can also fall
	// when a bucket expires even as calls in the newest bucket continue to rise.
	// Expiry can mask a late call in an older bucket when the newest bucket stays idle.
	return a.calls > previous.calls || a.latestCalls > previous.latestCalls || a.seen.After(previous.seen)
}

type capturedPlanText struct {
	planID    string
	text      string
	truncated bool
}

// Round captures the plans of stmts, in their order, and passes each event to write. An event that write refuses
// leaves its plan without one: the next round that finds the plan in use decides its event again, from the plans in
// use by then, so a recorded plan that does not run again gets none. An event that write accepted but the journal
// then failed to store is lost: the plan gets its next event at the daily confirmation. Round returns an error when
// the statistics view cannot be read.
func (p *PlanCapture) Round(
	ctx context.Context,
	now time.Time,
	stmts []CaptureStatement,
	write func(PlanEvent) error,
) (CaptureRound, error) {
	charted := make(map[statementIdentity]bool, len(stmts))
	for _, stmt := range stmts {
		charted[stmt.identity()] = true
	}
	for id, st := range p.states {
		maps.DeleteFunc(st.written, func(_ planEventKey, written time.Time) bool {
			return now.Sub(written) >= planConfirmInterval
		})
		if !charted[id] {
			if len(st.written) == 0 {
				delete(p.states, id)
			} else {
				st.resetReads()
			}
		}
	}
	var round CaptureRound
	if !p.router.deps.PlanConnAllowed() {
		round.Skipped = skippedReserved
		return round, nil
	}

	var due []statementIdentity
	for _, stmt := range stmts {
		id := stmt.identity()
		if st := p.states[id]; st != nil && st.skip > 0 {
			st.skip--
			continue
		}
		due = append(due, id)
	}
	if len(due) == 0 {
		return round, nil
	}

	work, skipped, err := p.readRound(ctx, due)
	if err != nil || skipped != "" {
		round.Skipped = skipped
		return round, err
	}
	for _, item := range work {
		if ctx.Err() != nil {
			break
		}
		if !p.router.deps.PlanConnAllowed() {
			round.Skipped = skippedReserved
			break
		}
		status, reserved := p.capture(ctx, now, item, write)
		if reserved {
			round.Skipped = skippedReserved
			break
		}
		if status != 0 {
			if round.Failed == nil {
				round.Failed = make(map[int]int)
			}
			round.Failed[status]++
		}
	}
	return round, ctx.Err()
}

func (s CaptureStatement) identity() statementIdentity {
	return statementIdentity{
		databaseOID: s.DatabaseOID,
		roleOID:     s.RoleOID,
		queryID:     s.QueryID,
	}
}

// captureWork is a statement found in the statistics view, with its recorded plans when the provider records them.
type captureWork struct {
	id       statementIdentity
	stmt     planStatement
	source   recordedPlanSource
	recorded []capturedPlan // read for statements with recorded plans
	readErr  error          // reading the recorded plans failed
}

// readRound reads the due statements, and the recorded plans of those that have them, in one statistics read that
// it releases before any planning connection opens.
func (p *PlanCapture) readRound(ctx context.Context, due []statementIdentity) ([]captureWork, string, error) {
	timeout := p.router.cfg.queryPlanTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout.value)
	defer cancel()

	conn, usingMetrics, resp := p.router.conn(ctx, timeout)
	if resp != nil {
		return nil, "", fmt.Errorf("opening the statistics view: %s", resp.Message)
	}
	if usingMetrics {
		_ = conn.Close() // before any statement runs on it
		return nil, skippedReserved, nil
	}
	read, resp := beginStatsReadOn(ctx, conn, false, timeout)
	if resp != nil {
		return nil, "", fmt.Errorf("opening the statistics view: %s", resp.Message)
	}
	defer read.close()
	source, resp := p.router.openListingSource(ctx, read.tx, timeout, chartedStatements)
	if resp != nil {
		return nil, "", fmt.Errorf("opening the statistics view: %s", resp.Message)
	}
	found, err := source.statementsByIdentity(ctx, due)
	if err != nil {
		return nil, "", fmt.Errorf("reading the charted statements: %w", err)
	}
	var work []captureWork
	var readFailed bool
	for _, id := range due {
		stmt, ok := found[id]
		if !ok {
			continue // not in the view now: no event
		}
		item := captureWork{
			id:     id,
			stmt:   stmt,
			source: source.recorded,
		}
		if stmt.recordedPlans > 0 {
			// A canceled query or server error can end this transaction. Unread statements are due
			// again at the next ranking. Generic plans use their own connections and deadlines.
			if readFailed || ctx.Err() != nil {
				continue
			}
			st := p.states[id]
			var known []string
			if st != nil && st.source == source.recorded.planSource() {
				known = slices.Sorted(maps.Keys(st.plans))
			}
			item.recorded, item.readErr = source.readCapturePlans(ctx, id, known)
			readFailed = item.readErr != nil
		}
		work = append(work, item)
	}
	return work, "", nil
}

// capture records the plan a statement uses now and returns the status of a failure, 0 on success. It reports
// reserved when planning stopped because the metrics connection became reserved: the round ends there, and the
// statement does not wait.
func (p *PlanCapture) capture(
	ctx context.Context,
	now time.Time,
	item captureWork,
	write func(PlanEvent) error,
) (status int, reserved bool) {
	source := PlanSourceGeneric
	if item.stmt.recordedPlans > 0 {
		source = item.source.planSource()
	}
	st := p.states[item.id]
	if st == nil {
		st = &captureState{written: make(map[planEventKey]time.Time)}
		p.states[item.id] = st
	}
	if st.source != source {
		st.resetReads()
		st.source, st.lastSingle = source, ""
	}

	switch {
	case source != PlanSourceGeneric && item.readErr != nil:
		status = 503
	case source != PlanSourceGeneric:
		p.recordedEvents(now, st, item, write)
	case item.stmt.listingReason() != "":
		status = 400 // Netdata does not explain it: the same refusal as Query Plan, before any connection
	default:
		status = p.genericEvent(ctx, now, st, item, write)
		if status != 0 && !p.router.deps.PlanConnAllowed() {
			return 0, true // planning met the reservation: not the statement's failure
		}
	}
	if ctx.Err() != nil {
		return 0, false // stopping: not the statement's failure
	}
	switch status {
	case 0:
		st.failures = 0
	case 400:
		st.skip = captureRoundsPerDay
	default:
		st.failures++
		st.skip = min(1<<min(st.failures-1, 16), captureRoundsPerDay)
	}
	return status, false
}

// genericEvent plans the statement and records its sole fingerprint for this interval.
func (p *PlanCapture) genericEvent(
	ctx context.Context,
	now time.Time,
	st *captureState,
	item captureWork,
	write func(PlanEvent) error,
) int {
	timeout := p.router.cfg.queryPlanTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout.value)
	defer cancel()

	stmt := item.stmt
	generic, resp := p.router.planGeneric(ctx, timeout, &stmt, false)
	if resp != nil {
		return resp.Status
	}
	fingerprint := planFingerprint(planRows(generic.plan.root))
	event, previous := st.observe(fingerprint)
	key := planEventKey{st.source, fingerprint}
	if _, written := st.written[key]; written {
		return 0
	}
	ev := PlanEvent{
		Event:               event,
		Source:              PlanSourceGeneric,
		Fingerprint:         fingerprint,
		PreviousFingerprint: previous,
	}
	ev.Plan, ev.PlanTruncated = capText(renderPlanText(generic.plan.root), maxEventPlanBytes)
	if write(newPlanEvent(now, &stmt, item.id, ev, nodeLabel(generic.plan.root))) == nil {
		st.written[key] = now
	}
	return 0
}

// recordedEvents groups the plans used since the previous round before classifying their events.
func (p *PlanCapture) recordedEvents(now time.Time, st *captureState, item captureWork, write func(PlanEvent) error) {
	first := st.plans == nil
	// The texts of the fingerprints of the plans read now: a plan ID read again later brings its text again.
	texts := make(map[string]capturedPlanText)
	type inUse struct {
		fingerprint string
		text        *capturedPlanText // of the plan with the most time among those in use, when read now
	}
	var order []*inUse
	byFingerprint := make(map[string]*inUse)
	plans := make(map[string]capturedPlanState, len(item.recorded))
	type planStats struct {
		calls     int64
		totalTime float64
	}
	stats := make(map[string]planStats) // of all plans with a fingerprint

	for _, plan := range item.recorded { // ranked by total time
		state, known := st.plans[plan.id]
		var read *capturedPlanText
		if !known || plan.hasText {
			text := plan.text
			truncated := item.source.kind == recordedPlansPgStatMonitor && plan.textBytes >= pgsmPlanTextLimit
			if item.source.kind == recordedPlansPgStatMonitor {
				text = pgsmFingerprintText(text, truncated)
			}
			fingerprint := planFingerprint(parseTextPlan(text))
			if fingerprint == "" {
				continue // nothing complete to fingerprint
			}
			read = &capturedPlanText{
				planID:    plan.id,
				text:      plan.text,
				truncated: truncated,
			}
			if _, ok := texts[fingerprint]; !ok {
				texts[fingerprint] = *read
			}
			state.fingerprint = fingerprint
		}
		used := false
		switch {
		case first && item.source.kind == recordedPlansAurora:
			// Aurora keeps plans and their statistics until a reset, so the plan with the most time may be one no
			// longer in use: the first read is the baseline.
		case first:
			used = true // pg_stat_monitor keeps recent buckets only
		case !known:
			used = true
		default:
			used = plan.activity.advancedSince(state.activity)
		}
		state.activity = plan.activity
		plans[plan.id] = state

		if _, ok := texts[state.fingerprint]; !ok {
			texts[state.fingerprint] = st.texts[state.fingerprint]
		}
		s := stats[state.fingerprint]
		stats[state.fingerprint] = planStats{
			calls:     s.calls + plan.activity.calls,
			totalTime: s.totalTime + plan.totalTime,
		}
		if used && byFingerprint[state.fingerprint] == nil {
			u := &inUse{
				fingerprint: state.fingerprint,
				text:        read,
			}
			byFingerprint[state.fingerprint] = u
			order = append(order, u)
		}
	}
	st.plans, st.texts = plans, texts

	if len(order) == 0 {
		return
	}
	var single string
	if len(order) == 1 {
		single = order[0].fingerprint
	}
	event, previous := st.observe(single)
	for _, u := range order {
		f := u.fingerprint
		key := planEventKey{st.source, f}
		if _, written := st.written[key]; written {
			continue
		}
		// The event shows the text of the plan in use when this read returned it, else the text kept for f, and the
		// ID of the plan that text belongs to.
		text := st.texts[f]
		if u.text != nil {
			text = *u.text
		}
		ev := PlanEvent{
			Event:               event,
			Source:              st.source,
			Fingerprint:         f,
			PreviousFingerprint: previous,
			EnginePlanID:        text.planID,
			HasStats:            true,
			Calls:               stats[f].calls,
			TotalTime:           stats[f].totalTime,
		}
		plan, cut := capText(text.text, maxEventPlanBytes)
		ev.Plan, ev.PlanTruncated = plan, cut || text.truncated
		root := textPlanRootLabel(strings.SplitN(text.text, "\n", 2)[0])
		if write(newPlanEvent(now, &item.stmt, item.id, ev, root)) == nil {
			st.written[key] = now
		}
	}
}

// newPlanEvent completes an event with the statement and a message that names the event, the root node and the
// fingerprint.
func newPlanEvent(now time.Time, stmt *planStatement, id statementIdentity, ev PlanEvent, root string) PlanEvent {
	ev.Time = now
	ev.Database = stmt.database
	ev.User = stmt.roleName
	ev.QueryID = id.queryID
	ev.Statement, _ = capText(stmt.text, maxEventStatementBytes)

	kind := "Generic plan"
	if ev.Source != PlanSourceGeneric {
		kind = "Recorded plan"
	}
	verb := "in use"
	if ev.Event == PlanEventChanged {
		verb = "changed to"
	}
	var b strings.Builder
	fmt.Fprintf(
		&b,
		"%s %s %s (fingerprint %s",
		kind,
		verb,
		strmutil.TruncateText(root, maxPlanRootLabelLength),
		ev.Fingerprint,
	)
	if ev.PreviousFingerprint != "" {
		fmt.Fprintf(&b, ", was %s", ev.PreviousFingerprint)
	}
	fmt.Fprintf(&b, ") for query ID %d in database %s as %s", id.queryID, orUnknown(ev.Database), orUnknown(ev.User))
	ev.Message = b.String()
	return ev
}

// capText cuts text to at most limit bytes on a character boundary and reports whether it did.
func capText(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	return strmutil.TruncateText(text, limit), true
}

// planSource names the plan history source of recorded plans.
func (r recordedPlanSource) planSource() string {
	if r.kind == recordedPlansAurora {
		return PlanSourceAurora
	}
	return PlanSourcePgStatMonitor
}

// ROWS FROM zips the chart identity arrays before aggregation. PostgreSQL's multi-array unnest is unqualified only.
const captureIdentityJoin = `JOIN ROWS FROM (pg_catalog.unnest($3::pg_catalog.text[]), pg_catalog.unnest($4::pg_catalog.text[]),
    pg_catalog.unnest($5::pg_catalog.text[])) AS k(dbid, userid, queryid)
    ON s.dbid OPERATOR(pg_catalog.=) k.dbid::pg_catalog.oid
    AND s.userid OPERATOR(pg_catalog.=) k.userid::pg_catalog.oid
    AND s.queryid OPERATOR(pg_catalog.=) k.queryid::pg_catalog.int8`

// statementsByIdentity reads one statement per chart across its eligible provider rows.
func (s *statementSource) statementsByIdentity(
	ctx context.Context,
	ids []statementIdentity,
) (map[statementIdentity]planStatement, error) {
	dbids, roles, queryIDs := make([]string, len(ids)), make([]string, len(ids)), make([]string, len(ids))
	for i, id := range ids {
		dbids[i] = strconv.FormatUint(uint64(id.databaseOID), 10)
		roles[i] = strconv.FormatUint(uint64(id.roleOID), 10)
		queryIDs[i] = strconv.FormatInt(id.queryID, 10)
	}
	rows, err := s.readStatements(ctx, s.verifiedRowsSQL(s.statements, `s."query"`, "false"), dbids, roles, queryIDs)
	if err != nil {
		return nil, err
	}
	found := make(map[statementIdentity]planStatement, len(rows))
	for _, row := range rows {
		found[row.identity] = row
	}
	return found, nil
}

// capturedPlan is a recorded plan of a statement identity with the statistics of its executions.
type capturedPlan struct {
	id        string
	activity  planActivity
	totalTime float64
	text      string
	hasText   bool
	textBytes int64
}

// capturePlansSQL groups the recorded plans of one statement identity ($3 database OID, $4 role OID, $5 query ID) by
// plan ID, over every view row of the identity. It reads the text of the plan IDs that are not in $6.
func (r recordedPlanSource) capturePlansSQL() string {
	var group string
	switch r.kind {
	case recordedPlansPgStatMonitor:
		// Sum the newest bucket across all applications and clients of this statement.
		group = `SELECT b.planid::pg_catalog.text AS planid, pg_catalog.sum(b.calls)::pg_catalog.int8 AS calls,
    pg_catalog.sum(b.total_exec_time)::pg_catalog.float8 AS total_time, b.seen,
    (pg_catalog.sum(b.calls) FILTER (WHERE b.bucket_start_time = b.seen))::pg_catalog.int8 AS latest_calls,
    pg_catalog.max(b.query_plan) AS plan_text
  FROM (
    SELECT s.planid, s.calls, s.total_exec_time, s.query_plan, s.bucket_start_time,
      pg_catalog.max(s.bucket_start_time) OVER (PARTITION BY s.planid) AS seen
    FROM ` + r.view + ` s
    WHERE s.cmd_type <> 0 AND s.planid IS NOT NULL AND s.dbid = $3 AND s.userid = $4 AND s.queryid = $5` + r.nestingFilter("s") + `
  ) b GROUP BY b.planid, b.seen`
	case recordedPlansAurora:
		group = `SELECT a.planid::pg_catalog.text AS planid, pg_catalog.sum(a.calls)::pg_catalog.int8 AS calls,
    pg_catalog.sum(a.total_exec_time)::pg_catalog.float8 AS total_time, pg_catalog.max(a.plan_captured_time) AS seen,
    NULL::pg_catalog.int8 AS latest_calls,
    pg_catalog.max(a.explain_plan) AS plan_text
  FROM pg_catalog.aurora_stat_plans(true) a
  WHERE a.plan_type::pg_catalog.text = ANY (ARRAY['estimate', 'actual']) AND a.dbid = $3 AND a.userid = $4
    AND a.queryid = $5` + r.nestingFilter("a") + `
  GROUP BY a.planid`
	}
	return verifiedStatsReadSQL + `SELECT p.planid, p.calls, p.total_time, p.seen, p.latest_calls,
  CASE WHEN p.planid <> ALL ($6::pg_catalog.text[]) THEN p.plan_text END, pg_catalog.octet_length(p.plan_text), verified.ok
FROM verified LEFT JOIN (
  SELECT g.* FROM (` + group + `) g
  WHERE g.plan_text IS NOT NULL AND g.plan_text <> '` + insufficientPrivilegeText + `'
) p ON verified.ok
ORDER BY p.total_time DESC NULLS LAST, p.planid`
}

// readCapturePlans returns the recorded plans of a statement identity ranked by total time, with the text of the
// plans whose IDs are not known.
func (s *statementSource) readCapturePlans(
	ctx context.Context,
	id statementIdentity,
	known []string,
) ([]capturedPlan, error) {
	if known == nil {
		known = []string{}
	}
	rows, err := s.tx.QueryContext(ctx, s.recorded.capturePlansSQL(), s.view.extensionOID, s.view.viewOID,
		id.databaseOID, id.roleOID, id.queryID, known)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var plans []capturedPlan
	for rows.Next() {
		var planID, text sql.NullString
		var calls, latestCalls, textBytes sql.NullInt64
		var totalTime sql.NullFloat64
		var seen sql.NullTime
		var verified bool
		if err := rows.Scan(&planID, &calls, &totalTime, &seen, &latestCalls, &text, &textBytes, &verified); err != nil {
			return nil, err
		}
		if !verified {
			return nil, errStatsViewChanged
		}
		if !planID.Valid {
			continue
		}
		plans = append(plans, capturedPlan{
			id:        planID.String,
			activity:  planActivity{calls: calls.Int64, latestCalls: latestCalls.Int64, seen: seen.Time},
			totalTime: totalTime.Float64,
			text:      strings.ToValidUTF8(text.String, "�"),
			hasText:   text.Valid,
			textBytes: textBytes.Int64,
		})
	}
	return plans, rows.Err()
}
