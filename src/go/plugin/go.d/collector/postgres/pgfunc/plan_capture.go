// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// Limits of one plan history event.
const (
	maxEventPlanBytes      = 64 << 10
	maxEventStatementBytes = 16 << 10
)

// planConfirmInterval bounds the events of a statement's plan per interval: one for an estimated generic plan, one
// observed and one changed for a recorded plan, so events stay bounded by the distinct plans a statement uses in a day
// even when plans alternate. A plan still in use gets an event again after it, so that every plan in use within the
// history's retention has an event.
const planConfirmInterval = 24 * time.Hour

// maxMessageStatementLength bounds the statement excerpt of an event message; the event carries the statement text.
const maxMessageStatementLength = 80

// A failed statement skips at most one day of rankings. A round follows each statement ranking, every five minutes
// (statementRankEvery in the collector package).
const captureRoundsPerDay = 24 * 60 / 5

// CaptureStatement is the pg_stat_statements identity of a statement: the database and role OIDs the provider
// recorded, and the query ID, which pg_stat_monitor computes the same way. A capture round names the charted
// statements by it; several Row IDs can share one.
type CaptureStatement struct {
	DatabaseOID uint32
	RoleOID     uint32
	QueryID     int64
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
	router *Router
	states map[CaptureStatement]*statementCapture
}

// NewPlanCapture creates independent capture state using this job's planning configuration and connections.
func (r *Router) NewPlanCapture() *PlanCapture {
	return &PlanCapture{
		router: r,
		states: make(map[CaptureStatement]*statementCapture),
	}
}

// statementCapture is what capture remembers about one statement between rounds. A statement out of the charts keeps
// its last plan and recent event times while an event younger than planConfirmInterval holds back another. A
// statement back in the charts gets no event its plans already had.
type statementCapture struct {
	source string // the plan source this state belongs to
	retry  retry

	written map[planEventKey]time.Time // journal events within the confirmation interval
	last    *shapeSeen                 // the plan of the previous nonempty interval, nil before the first

	// Recorded plans.
	plans map[string]knownPlan       // by engine plan ID, as the last read returned them; nil before the first
	texts map[string]fingerprintText // by fingerprint of the plans last read, the text of a plan with it
}

type planEventKey struct {
	source, fingerprint, event string
}

// shapeSeen is the plan a statement used in a capture interval: its estimated generic plan, or its main recorded
// shape, the one with the most calls. A changed event names the previous one.
type shapeSeen struct {
	fingerprint string
	text        string  // capped at maxEventPlanBytes
	summary     string  // the tables and indexes the plan reads
	cost        float64 // the estimated total cost of a generic plan's top node
}

// wrote reports whether the fingerprint has an event within the confirmation interval.
func (st *statementCapture) wrote(fingerprint string) bool {
	return st.wroteEvent(fingerprint, PlanEventObserved) || st.wroteEvent(fingerprint, PlanEventChanged)
}

func (st *statementCapture) wroteEvent(fingerprint, event string) bool {
	_, ok := st.written[planEventKey{st.source, fingerprint, event}]
	return ok
}

// resetReads discards retry and provider state when the source changes or a statement leaves the charts.
func (st *statementCapture) resetReads() {
	st.retry = retry{}
	st.plans, st.texts = nil, nil
}

// retry is the backoff of a statement whose capture failed, in rounds.
type retry struct {
	failures int // consecutive failed rounds
	skip     int // rounds to skip before the next attempt
}

// due reports whether the statement is captured this round. A round it skips counts toward its wait.
func (r *retry) due() bool {
	if r.skip > 0 {
		r.skip--
		return false
	}
	return true
}

// record applies the status of a capture, 0 on success. A statement Netdata does not explain (400) waits a day; other
// failures wait twice as long each time, up to a day.
func (r *retry) record(status int) {
	switch status {
	case 0:
		r.failures = 0
	case 400:
		r.skip = captureRoundsPerDay
	default:
		r.failures++
		r.skip = min(1<<min(r.failures-1, 16), captureRoundsPerDay)
	}
}

type knownPlan struct {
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

type fingerprintText struct {
	planID    string
	text      string
	truncated bool
}

// Round captures the plans of stmts, in their order, and passes each event to write. An event that write refuses
// leaves its plan without one: the next round that finds the plan in use decides its event again, from the plans in
// use by then, so a recorded plan that does not run again gets none. An event that write accepted but the journal
// then failed to store is lost: the plan gets its next event at the daily confirmation. Round returns an error when
// the statistics view cannot be read or ctx ends during the round. When the metrics connection is or becomes
// reserved, Round skips the rest of the round and returns no error, even when ctx ends at the same time.
func (p *PlanCapture) Round(
	ctx context.Context,
	now time.Time,
	stmts []CaptureStatement,
	write func(PlanEvent) error,
) (CaptureRound, error) {
	charted := make(map[CaptureStatement]bool, len(stmts))
	for _, stmt := range stmts {
		charted[stmt] = true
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
	failed, err := p.captureDue(ctx, now, stmts, write)
	round := CaptureRound{Failed: failed}
	if errors.Is(err, ErrMetricsReserved) {
		round.Skipped, err = ErrMetricsReserved.Error(), nil
	}
	return round, err
}

// captureDue captures the statements that are not waiting to retry and counts the failed ones by response status. It
// returns ErrMetricsReserved when the metrics connection is or becomes reserved: the rest of the round is skipped.
func (p *PlanCapture) captureDue(
	ctx context.Context,
	now time.Time,
	stmts []CaptureStatement,
	write func(PlanEvent) error,
) (failed map[int]int, err error) {
	if !p.router.deps.PlanConnAllowed() {
		return nil, ErrMetricsReserved
	}

	var due []CaptureStatement
	for _, stmt := range stmts {
		if st := p.states[stmt]; st != nil && !st.retry.due() {
			continue
		}
		due = append(due, stmt)
	}
	if len(due) == 0 {
		return nil, nil
	}

	work, recorder, err := p.readRound(ctx, due)
	if err != nil {
		return nil, err
	}
	run := captureRun{
		capture:  p,
		now:      now,
		write:    write,
		recorder: recorder,
	}
	for _, item := range work {
		if ctx.Err() != nil {
			break
		}
		if !p.router.deps.PlanConnAllowed() {
			return failed, ErrMetricsReserved
		}
		status, reserved := run.captureOne(ctx, item)
		if reserved {
			return failed, ErrMetricsReserved
		}
		if status != 0 {
			if failed == nil {
				failed = make(map[int]int)
			}
			failed[status]++
		}
	}
	return failed, ctx.Err()
}

// captureCandidate is a statement found in the statistics view, with its recorded plans when the provider records them.
type captureCandidate struct {
	stmt     viewStatement
	recorded []recordedPlanSnapshot // read for statements with recorded plans
	readErr  error                  // reading the recorded plans failed
}

// readRound reads the due statements, and the recorded plans of those that have them, in one statistics read that
// it releases before any planning connection opens, and the plan recorder of the view. It returns ErrMetricsReserved
// when the metrics connection is reserved.
func (p *PlanCapture) readRound(
	ctx context.Context,
	due []CaptureStatement,
) ([]captureCandidate, planRecorder, error) {
	timeout := p.router.cfg.queryPlanTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout.duration)
	defer cancel()

	conn, err := p.router.deps.PrivateConn(ctx)
	if errors.Is(err, ErrMetricsReserved) {
		return nil, planRecorder{}, ErrMetricsReserved
	}
	if err != nil {
		return nil, planRecorder{}, fmt.Errorf("opening the statistics view: %w", err)
	}
	reader, resp := p.router.openStatsViewReader(ctx, conn, false, timeout, groupByChartIdentity)
	if resp != nil {
		return nil, planRecorder{}, fmt.Errorf("opening the statistics view: %s", resp.Message)
	}
	defer reader.close()
	found, err := reader.statementsByIdentity(ctx, due)
	if err != nil {
		return nil, planRecorder{}, fmt.Errorf("reading the charted statements: %w", err)
	}
	var work []captureCandidate
	var readFailed bool
	for _, id := range due {
		stmt, ok := found[id]
		if !ok {
			continue // not in the view now: no event
		}
		item := captureCandidate{stmt: stmt}
		if stmt.recordedPlans > 0 {
			// A canceled query or server error can end this transaction. Unread statements are due
			// again at the next ranking. Generic plans use their own connections and deadlines.
			if readFailed || ctx.Err() != nil {
				continue
			}
			st := p.states[id]
			var known []string
			if st != nil && st.source == reader.recorded.planSource() {
				known = slices.Sorted(maps.Keys(st.plans))
			}
			item.recorded, item.readErr = reader.readIdentityPlans(ctx, id, known)
			readFailed = item.readErr != nil
		}
		work = append(work, item)
	}
	return work, reader.recorded, nil
}

// captureRun captures the statements one round read: the round's time, its event writer and the plan recorder of the
// statistics view it read.
type captureRun struct {
	capture  *PlanCapture
	now      time.Time
	write    func(PlanEvent) error
	recorder planRecorder
}

// captureOne records the plan a statement uses now and returns the status of a failure, 0 on success. It reports
// reserved when planning stopped because the metrics connection became reserved: the round ends there, and the
// statement does not wait.
func (r *captureRun) captureOne(ctx context.Context, item captureCandidate) (status int, reserved bool) {
	source := PlanSourceGeneric
	if item.stmt.recordedPlans > 0 {
		source = r.recorder.planSource()
	}
	st := r.capture.states[item.stmt.identity]
	if st == nil {
		st = &statementCapture{written: make(map[planEventKey]time.Time)}
		r.capture.states[item.stmt.identity] = st
	}
	if st.source != source {
		st.resetReads()
		st.source, st.last = source, nil
	}

	switch {
	case source != PlanSourceGeneric && item.readErr != nil:
		status = 503
	case source != PlanSourceGeneric:
		r.recordedEvents(st, item)
	case item.stmt.refusalReason() != "":
		// No planning connection was opened. Unlike a refusal found while planning, this one does not wait a day:
		// the next ranking may have a server-recorded plan.
		st.retry.failures = 0
		return 400, false
	default:
		status = r.genericEvent(ctx, st, item)
		if status != 0 && !r.capture.router.deps.PlanConnAllowed() {
			return 0, true // planning met the reservation: not the statement's failure
		}
	}
	if ctx.Err() != nil {
		return 0, false // stopping: not the statement's failure
	}
	st.retry.record(status)
	return status, false
}

// genericEvent plans the statement and writes an event for its plan: a plan other than the previous interval's is a
// change. A plan with an event of either kind within the confirmation interval gets none.
func (r *captureRun) genericEvent(ctx context.Context, st *statementCapture, item captureCandidate) int {
	timeout := r.capture.router.cfg.queryPlanTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout.duration)
	defer cancel()

	stmt := item.stmt
	generic, resp := r.capture.router.planGeneric(ctx, timeout, &stmt, false)
	if resp != nil {
		return resp.Status
	}
	rows := generic.plan.Rows()
	text, truncated := capText(generic.plan.Text(), maxEventPlanBytes)
	current := shapeSeen{
		fingerprint: explain.Fingerprint(rows),
		text:        text,
		summary:     planSummary(rows),
	}
	if len(rows) > 0 && rows[0].Estimated {
		current.cost = rows[0].TotalCost
	}
	previous := st.last
	st.last = &current
	if st.wrote(current.fingerprint) {
		return 0
	}
	ev := PlanEvent{
		Event:         PlanEventObserved,
		Source:        PlanSourceGeneric,
		Fingerprint:   current.fingerprint,
		Plan:          text,
		PlanTruncated: truncated,
	}
	now := messagePlan{summary: current.summary, detail: estimatedCost(current.cost)}
	var before *messagePlan
	if previous != nil && previous.fingerprint != current.fingerprint {
		ev.Event, ev.PreviousFingerprint, ev.PreviousPlan = PlanEventChanged, previous.fingerprint, previous.text
		before = &messagePlan{summary: previous.summary, detail: estimatedCost(previous.cost)}
	}
	r.emit(st, &stmt, ev, now, before)
	return 0
}

func estimatedCost(cost float64) string {
	return fmt.Sprintf("estimated cost %.2f", cost)
}

// recordedEvents classifies the recorded plans used since the previous round and writes their events. The shape with
// the most calls is the statement's main plan, and a main plan other than the previous interval's is a change. Each
// shape gets at most one observed and one changed event within the confirmation interval.
func (r *captureRun) recordedEvents(st *statementCapture, item captureCandidate) {
	inUse := r.foldRecorded(st, item.recorded)
	if len(inUse) == 0 {
		return
	}
	main := 0 // ties go to the shape with more time, ranked first
	var allCalls int64
	shapes := make([]shapeSeen, len(inUse))
	planIDs := make([]string, len(inUse))
	for i, u := range inUse {
		allCalls += u.recentCalls
		if u.recentCalls > inUse[main].recentCalls {
			main = i
		}
		// The event shows the text of the plan in use when this read returned it, else the text kept for the
		// fingerprint, and the ID of the plan that text belongs to.
		text := st.texts[u.fingerprint]
		if u.text != nil {
			text = *u.text
		}
		capped, cut := capText(text.text, maxEventPlanBytes)
		planIDs[i] = text.planID
		shapes[i] = shapeSeen{
			fingerprint: u.fingerprint,
			text:        capped,
			summary:     textPlanSummary(capped, cut || text.truncated),
		}
		inUse[i].truncated = cut || text.truncated
	}
	share := func(i int) float64 {
		if allCalls == 0 {
			return 0
		}
		return float64(inUse[i].recentCalls) / float64(allCalls)
	}

	previous := st.last
	mainShape := shapes[main] // a copy: the state keeps no other shape's text
	st.last = &mainShape
	changed := previous != nil && previous.fingerprint != shapes[main].fingerprint
	for i, u := range inUse {
		event := PlanEventObserved
		switch {
		case i == main && changed && !st.wroteEvent(u.fingerprint, PlanEventChanged):
			event = PlanEventChanged
		case st.wrote(u.fingerprint):
			continue
		}
		ev := PlanEvent{
			Event:         event,
			Source:        st.source,
			Fingerprint:   u.fingerprint,
			EnginePlanID:  planIDs[i],
			Plan:          shapes[i].text,
			PlanTruncated: u.truncated,
			HasStats:      true,
			Calls:         u.calls,
			TotalTime:     u.totalTime,
			CallsPercent:  math.Round(1000*share(i)) / 10, // one decimal, as the journal field shows it
		}
		now := messagePlan{summary: shapes[i].summary, detail: formatShare(share(i)) + " of calls"}
		var before *messagePlan
		if event == PlanEventChanged {
			ev.PreviousFingerprint, ev.PreviousPlan = previous.fingerprint, previous.text
			before = &messagePlan{summary: previous.summary, detail: "no calls since the previous capture"}
			isPrevious := func(u recordedUse) bool { return u.fingerprint == previous.fingerprint }
			if j := slices.IndexFunc(inUse, isPrevious); j >= 0 {
				before.detail = formatShare(share(j)) + " of calls"
			}
		} else if u.calls > 0 {
			now.detail += ", " + formatMillis(u.totalTime/float64(u.calls)) + " mean"
		}
		r.emit(st, &item.stmt, ev, now, before)
	}
}

// recordedUse is a fingerprint of the recorded plans used since the previous round.
type recordedUse struct {
	fingerprint string
	text        *fingerprintText // of the plan with the most time among those in use, when read now
	truncated   bool             // the event's plan text misses its end
	// The statistics of all plans read now with this fingerprint.
	calls     int64
	totalTime float64
	// recentCalls rank the shapes in use for the main plan: pg_stat_monitor's calls in its retained buckets, Aurora's
	// calls since the previous read, as Aurora keeps statistics until a reset.
	recentCalls int64
}

// foldRecorded updates the statement's known plans and texts with the plans read now, and returns the fingerprints in
// use since the previous round, ranked by total time.
func (r *captureRun) foldRecorded(st *statementCapture, recorded []recordedPlanSnapshot) []recordedUse {
	first := st.plans == nil
	// The texts of the fingerprints of the plans read now: a plan ID read again later brings its text again.
	texts := make(map[string]fingerprintText)
	var inUse []recordedUse
	used := make(map[string]bool) // the fingerprints in inUse
	plans := make(map[string]knownPlan, len(recorded))
	type planStats struct {
		calls       int64
		totalTime   float64
		recentCalls int64
	}
	stats := make(map[string]planStats) // of all plans with a fingerprint

	for _, plan := range recorded { // ranked by total time
		state, known := st.plans[plan.id]
		var read *fingerprintText
		if !known || plan.hasText {
			fingerprint, truncated := r.recorder.fingerprint(plan.text, plan.textBytes)
			if fingerprint == "" {
				continue // nothing complete to fingerprint
			}
			read = &fingerprintText{
				planID:    plan.id,
				text:      plan.text,
				truncated: truncated,
			}
			if _, ok := texts[fingerprint]; !ok {
				texts[fingerprint] = *read
			}
			state.fingerprint = fingerprint
		}
		recentCalls := plan.activity.calls
		if r.recorder.kind == auroraRecorder && known {
			recentCalls = max(0, plan.activity.calls-state.activity.calls)
		}
		inUseNow := false
		switch {
		case first && r.recorder.kind == auroraRecorder:
			// Aurora keeps plans and their statistics until a reset, so the plan with the most time may be one no
			// longer in use: the first read is the baseline.
		case first:
			inUseNow = true // pg_stat_monitor keeps recent buckets only
		case !known:
			inUseNow = true
		default:
			inUseNow = plan.activity.advancedSince(state.activity)
		}
		state.activity = plan.activity
		plans[plan.id] = state

		if _, ok := texts[state.fingerprint]; !ok {
			texts[state.fingerprint] = st.texts[state.fingerprint]
		}
		s := stats[state.fingerprint]
		stats[state.fingerprint] = planStats{
			calls:       s.calls + plan.activity.calls,
			totalTime:   s.totalTime + plan.totalTime,
			recentCalls: s.recentCalls + recentCalls,
		}
		if inUseNow && !used[state.fingerprint] {
			used[state.fingerprint] = true
			inUse = append(inUse, recordedUse{
				fingerprint: state.fingerprint,
				text:        read,
			})
		}
	}
	st.plans, st.texts = plans, texts

	for i := range inUse {
		s := stats[inUse[i].fingerprint]
		inUse[i].calls, inUse[i].totalTime, inUse[i].recentCalls = s.calls, s.totalTime, s.recentCalls
	}
	return inUse
}

// messagePlan is how an event message names a plan: the tables and indexes it reads, then its estimated cost or
// share of calls.
type messagePlan struct {
	summary, detail string
}

// emit completes the event with the statement and its message, writes it and marks it written when write accepts it.
func (r *captureRun) emit(st *statementCapture, stmt *viewStatement, ev PlanEvent, now messagePlan, before *messagePlan) {
	ev.Database = stmt.database
	ev.User = stmt.roleName
	ev.QueryID = stmt.identity.QueryID
	ev.Statement, _ = capText(stmt.text, maxEventStatementBytes)
	if stmt.queryPlanRowID != "" {
		ev.StatementID = statementOptionID(stmt.queryPlanRowID)
	}
	ev.Message = planEventMessage(&ev, now, before)
	if r.write(ev) == nil {
		st.written[planEventKey{st.source, ev.Fingerprint, ev.Event}] = r.now
	}
}

// planEventMessage leads with what happened and the statement, then where it ran and the plan: "Recorded plan
// changed: SELECT ... (shop · app): Index Scan using i on t (20% of calls) → Seq Scan on t (80% of calls)".
func planEventMessage(ev *PlanEvent, now messagePlan, before *messagePlan) string {
	kind := "Recorded plan"
	if ev.Source == PlanSourceGeneric {
		kind = "Estimated generic plan"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s: %s (%s · %s): ", kind, ev.Event, oneLine(ev.Statement, maxMessageStatementLength),
		orUnknown(ev.Database), orUnknown(ev.User))
	if before != nil {
		fmt.Fprintf(&b, "%s (%s) → ", before.summary, before.detail)
	}
	fmt.Fprintf(&b, "%s (%s)", now.summary, now.detail)
	return b.String()
}

// capText cuts text to at most limit bytes on a character boundary and reports whether it did.
func capText(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	return strmutil.TruncateText(text, limit), true
}
