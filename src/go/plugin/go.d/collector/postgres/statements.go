// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const (
	// One pg_stat_statements read builds every entry under the extension's lock (about 15 ms at 5,000 entries), so
	// snapshots are taken every 10 seconds, or every update interval when that is longer; the per-second averages
	// of each window are written at every update interval until the next snapshot.
	statementReadEvery = 10 * time.Second
	// A window longer than this many read intervals (a long read outage) starts a new baseline instead of
	// publishing a long average as current.
	statementMaxWindows = 3
	// Missing, not preloaded or not readable: detection is retried this often.
	statementDetectEvery = 5 * time.Minute
	// The statements with their own charts are ranked again this often.
	statementRankEvery = 5 * time.Minute
	// A selected statement yields only to one spending more than this many times its time.
	statementRetainFactor = 2
	// A selected statement also stays against statements below this many milliseconds per second, so a near-idle
	// tail does not rotate.
	statementIdleMsPerSecond = 0.01
)

// Field order of the server and per-statement measure sets.
const (
	stmtCalls = iota
	stmtExecTime
	stmtPlanTime
	stmtExecLatency
	stmtPlanLatency
	stmtRows
	stmtSharedHit
	stmtSharedRead
	stmtTempRead
	stmtTempWritten
	statementFieldCount
)

// serverStatementFieldCount: the server measure set has the fields up to rows.
const serverStatementFieldCount = stmtRows + 1

var statementFieldNames = [statementFieldCount]string{
	"calls", "exec_time", "plan_time", "exec_latency", "plan_latency", "rows",
	"shared_hit", "shared_read", "temp_read", "temp_written",
}

// statementStats is the pg_stat_statements state of one job. It is separate from collectedMetrics, which is reset
// every cycle: snapshots, scores and the values of the last window live across cycles.
type statementStats struct {
	source   *statementSource // nil until detected
	detectAt time.Time        // next detection attempt while source is nil
	readAt   time.Time        // last successful read, or the backoff start after repeated failures
	failures int

	facts    statementFacts // of the previous snapshot
	baseline bool           // prev is a comparable previous snapshot
	prev     map[statementKey]statementCounters
	cur      map[statementKey]statementCounters

	scores    map[statementKey]float64 // milliseconds spent since scoredAt
	scoredAt  time.Time
	rankedAt  time.Time             // zero until the first ranking
	own       map[statementKey]bool // Netdata's own statements, as last read
	selected  map[statementKey]*selectedStatement
	serverOn  bool // the server measure set is written
	server    [serverStatementFieldCount]float64
	entriesOn bool
	entries   [2]float64 // used, available
	deallocOn bool
	dealloc   [1]float64 // evictions per second
}

// selectedStatement is a statement with its own charts and the values of its last window.
type selectedStatement struct {
	database, user string
	inst           metrix.SnapshotMeasureSetGauge
	values         [statementFieldCount]float64
}

func newStatementStats() statementStats {
	return statementStats{
		prev:     make(map[statementKey]statementCounters),
		cur:      make(map[statementKey]statementCounters),
		scores:   make(map[statementKey]float64),
		selected: make(map[statementKey]*selectedStatement),
	}
}

// collectStatements takes a pg_stat_statements snapshot when one is due and turns it into per-second averages over
// the window since the previous one. A failed read keeps the previous snapshot and empties the held values, so the
// charts stay and show a gap.
func (c *Collector) collectStatements(now time.Time) {
	s := &c.stmts
	// pg_has_role('pg_read_all_stats', ...) needs PostgreSQL 10.
	if c.server.version < pgVersion10 {
		return
	}
	if s.source == nil {
		if now.Before(s.detectAt) {
			return
		}
		s.detectAt = now.Add(statementDetectEvery)
		src, err := c.detectStatementSource()
		if err != nil {
			c.warnStatements("detecting pg_stat_statements", err)
			return
		}
		if src == nil {
			return
		}
		s.source = src
	}

	interval := max(statementReadEvery, time.Duration(c.UpdateEvery)*time.Second)
	// Half an update interval absorbs scheduling jitter, so a read is not pushed to the next cycle.
	if !s.readAt.IsZero() && now.Sub(s.readAt)+time.Duration(c.UpdateEvery)*time.Second/2 < interval {
		return
	}

	if err := c.readStatements(now, interval); err != nil {
		c.warnStatements("reading pg_stat_statements", err)
		if statementSourceGone(err) {
			c.forgetStatements(now)
			return
		}
		s.emptyValues()
		// The first failure is retried at the next update interval, later ones at the read interval.
		if s.failures++; s.failures > 1 {
			s.readAt = now
		}
		return
	}
	s.failures, s.readAt = 0, now
}

func (c *Collector) warnStatements(operation string, err error) {
	c.Limit("postgres:"+operation, 1, queryWarningEvery).Warningf("%s: %v", operation, err)
}

// forgetStatements drops the state of a source that is gone; its charts expire.
func (c *Collector) forgetStatements(now time.Time) {
	c.stmts = newStatementStats()
	c.stmts.detectAt = now.Add(statementDetectEvery)
}

var errStatementSnapshotChanged = errors.New("pg_stat_statements source, settings or visibility changed during the snapshot")

// currentStatementSource pairs the installed column set with facts read using that set.
func (c *Collector) currentStatementSource() (*statementSource, statementFacts, error) {
	src := c.stmts.source
	facts, err := c.readStatementFacts(src)
	if err != nil {
		return nil, facts, err
	}
	if src.statementSourceID == facts.statementSourceID {
		return src, facts, nil
	}
	src, err = c.detectStatementSource()
	if err != nil || src == nil {
		return nil, facts, err
	}
	facts, err = c.readStatementFacts(src)
	if err == nil && src.statementSourceID != facts.statementSourceID {
		err = errStatementSnapshotChanged
	}
	return src, facts, err
}

// readStatementSnapshot fills scratch storage. Only a complete, comparable scan may advance the baseline or scores.
func (c *Collector) readStatementSnapshot(src *statementSource, facts statementFacts) (int64, error) {
	entries, err := c.readStatementEntries(src, facts, c.stmts.cur)
	if err != nil {
		return 0, err
	}
	after, err := c.readStatementFacts(src)
	if err != nil {
		return 0, err
	}
	if !facts.sameScan(after) {
		return 0, errStatementSnapshotChanged
	}
	return entries, nil
}

func (c *Collector) readStatements(now time.Time, interval time.Duration) error {
	s := &c.stmts
	src, facts, err := c.currentStatementSource()
	if err != nil {
		return err
	}
	if src == nil {
		c.forgetStatements(now)
		return nil
	}

	// track = none: entries stop counting, and zeros would look like an idle server.
	if facts.track == "none" {
		*s = newStatementStats()
		s.source = src
		return nil
	}

	clear(s.cur)
	entries, err := c.readStatementSnapshot(src, facts)
	if err != nil {
		clear(s.cur)
		return err
	}

	if src.entriesOnly() && !s.source.entriesOnly() {
		*s = newStatementStats()
	}
	s.source = src
	window := facts.now - s.facts.now
	rebase := s.needsRebase(src, facts, window, statementMaxWindows*interval.Seconds())
	if rebase && s.baseline {
		// Charts keep their place with a gap for the window that cannot be measured.
		s.emptyValues()
	}
	s.entriesOn = true
	s.entries = [2]float64{float64(entries), float64(max(src.max-entries, 0))}
	if src.entriesOnly() {
		s.finishSnapshot(facts)
		return nil
	}

	if rebase {
		clear(s.scores)
		s.scoredAt = now
		s.finishSnapshot(facts)
		return nil
	}

	// pg_stat_statements sets stats_reset only when pg_stat_statements_reset() removed every entry: all entries are
	// new then, and the evictions count restarted.
	fullReset := facts.deallocReset.Valid && s.facts.deallocReset.Valid && facts.deallocReset != s.facts.deallocReset
	prev := s.prev
	if fullReset {
		prev = nil
	}
	planning := src.planning && facts.trackPlanning
	ranking := c.MaxStatements > 0
	var total statementCounters
	for key, v := range s.cur {
		d := statementDelta(src, prev, key, v)
		total.calls += d.calls
		total.plans += d.plans
		total.rows += d.rows
		total.execTime += d.execTime
		total.planTime += d.planTime
		if ranking {
			s.scores[key] += d.execTime + d.planTime
		}
	}

	// On PostgreSQL 10–13, track=all includes nested work in both the inner query and its caller.
	s.serverOn = src.toplevel || facts.track != "all"
	if s.serverOn {
		v := statementValues(total, window, planning, 0)
		copy(s.server[:], v[:serverStatementFieldCount])
	}
	s.deallocOn = facts.dealloc.Valid && s.facts.dealloc.Valid
	if s.deallocOn {
		evictions := facts.dealloc.Int64 - s.facts.dealloc.Int64
		if fullReset {
			evictions = facts.dealloc.Int64
		}
		s.dealloc[0] = float64(max(evictions, 0)) / window
	}

	if ranking && (s.rankedAt.IsZero() || now.Sub(s.rankedAt) >= statementRankEvery) {
		// A text the DSN database's encoding cannot hold fails every read: the ranking keeps the last list, as
		// Netdata's own statements rarely change.
		if own, err := c.readOwnStatements(src); err != nil {
			c.warnStatements("reading the texts of Netdata's own statements, ranking with the last list, if any", err)
		} else {
			s.own = own
		}
		c.rankStatements(now, s.own)
	}
	for key, st := range s.selected {
		st.values = emptyStatementValues()
		if v, present := s.cur[key]; present {
			st.values = statementValues(statementDelta(src, prev, key, v), window, planning, src.blockSize)
		}
	}

	s.finishSnapshot(facts)
	return nil
}

// needsRebase reports whether a snapshot can only become the new baseline instead of measuring a window: there is no
// baseline yet; the source, the server or the entries visible to the role changed; pg_stat_statements.track changed
// while the source has no toplevel column to tell entries apart; or the window since the baseline is empty or longer
// than maxWindow seconds.
func (s *statementStats) needsRebase(src *statementSource, facts statementFacts, window, maxWindow float64) bool {
	return !s.baseline || facts.statementSourceID != s.facts.statementSourceID ||
		!facts.sameVisibility(s.facts) || (!src.toplevel && facts.track != s.facts.track) ||
		window <= 0 || window > maxWindow
}

func (s *statementStats) finishSnapshot(facts statementFacts) {
	s.prev, s.cur = s.cur, s.prev
	s.facts, s.baseline = facts, true
}

// statementDelta is an entry's increase since the previous snapshot. An entry that is new or was reset (any counter
// lower, or a changed stats_since on 1.11+) counts its whole value: in a comparable window it was created after the
// previous snapshot or hidden then, as pg_stat_statements hides an entry until its first call ends. Its stats_since
// can therefore predate the previous snapshot. Before 1.11 an entry evicted and recreated in one window with more
// calls than before counts only the difference.
func statementDelta(
	src *statementSource,
	prev map[statementKey]statementCounters,
	key statementKey,
	v statementCounters,
) statementCounters {
	old, ok := prev[key]
	reset := !ok || v.calls < old.calls || v.plans < old.plans || v.rows < old.rows || v.execTime < old.execTime ||
		v.planTime < old.planTime || v.sharedHit < old.sharedHit || v.sharedRead < old.sharedRead ||
		v.tempRead < old.tempRead || v.tempWritten < old.tempWritten || (src.statsSince && v.since != old.since)
	if reset {
		return v
	}
	return statementCounters{
		calls:       v.calls - old.calls,
		plans:       v.plans - old.plans,
		rows:        v.rows - old.rows,
		sharedHit:   v.sharedHit - old.sharedHit,
		sharedRead:  v.sharedRead - old.sharedRead,
		tempRead:    v.tempRead - old.tempRead,
		tempWritten: v.tempWritten - old.tempWritten,
		execTime:    v.execTime - old.execTime,
		planTime:    v.planTime - old.planTime,
	}
}

// statementValues turns a window's increase into per-second averages and mean latencies; a latency without
// completed (planned) statements and planning that is not tracked are unavailable (NaN, an empty value).
func statementValues(d statementCounters, window float64, planning bool, blockSize int64) [statementFieldCount]float64 {
	nan := math.NaN()
	v := [statementFieldCount]float64{
		stmtCalls:       float64(d.calls) / window,
		stmtExecTime:    d.execTime / window,
		stmtPlanTime:    nan,
		stmtExecLatency: nan,
		stmtPlanLatency: nan,
		stmtRows:        float64(d.rows) / window,
		stmtSharedHit:   float64(d.sharedHit*blockSize) / window,
		stmtSharedRead:  float64(d.sharedRead*blockSize) / window,
		stmtTempRead:    float64(d.tempRead*blockSize) / window,
		stmtTempWritten: float64(d.tempWritten*blockSize) / window,
	}
	if d.calls > 0 {
		v[stmtExecLatency] = d.execTime / float64(d.calls)
	}
	if planning {
		v[stmtPlanTime] = d.planTime / window
		if d.plans > 0 {
			v[stmtPlanLatency] = d.planTime / float64(d.plans)
		}
	}
	return v
}

func emptyStatementValues() [statementFieldCount]float64 {
	var v [statementFieldCount]float64
	for i := range v {
		v[i] = math.NaN()
	}
	return v
}

// emptyValues turns every held value into a gap; families that are not written stay unwritten.
func (s *statementStats) emptyValues() {
	empty := emptyStatementValues()
	copy(s.server[:], empty[:])
	s.entries = [2]float64{math.NaN(), math.NaN()}
	s.dealloc[0] = math.NaN()
	for _, st := range s.selected {
		st.values = empty
	}
}

// rankStatements selects the statements with their own charts by time spent since the last ranking. Netdata's own
// statements (own) take no slot, so they get no charts and no Plan History capture.
func (c *Collector) rankStatements(now time.Time, own map[statementKey]bool) {
	s := &c.stmts
	seconds := now.Sub(s.scoredAt).Seconds()
	type scored struct {
		key      statementKey
		score    float64
		retained bool
	}
	var ranked []scored
	for key := range s.cur {
		if own[key] {
			continue
		}
		item := scored{key: key}
		if seconds > 0 {
			item.score = s.scores[key] / seconds
		}
		if _, ok := s.selected[key]; ok {
			item.retained = true
			item.score = max(item.score*statementRetainFactor, statementIdleMsPerSecond)
		} else if item.score <= 0 {
			continue
		}
		ranked = append(ranked, item)
	}
	slices.SortFunc(ranked, func(a, b scored) int {
		if a.score != b.score {
			return cmp.Compare(b.score, a.score)
		}
		if a.retained != b.retained {
			if a.retained {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.key.dbid, b.key.dbid), cmp.Compare(a.key.userid, b.key.userid),
			cmp.Compare(a.key.queryid, b.key.queryid))
	})
	ranked = ranked[:min(int64(len(ranked)), c.MaxStatements)]

	keys := make([]statementKey, len(ranked))
	for i, item := range ranked {
		keys[i] = item.key
	}
	var dbs, users map[uint32]string
	if len(keys) > 0 {
		var err error
		if dbs, users, err = c.resolveStatementNames(keys); err != nil {
			c.warnStatements("resolving statement database and user names", err)
		}
	}

	selected := make(map[statementKey]*selectedStatement, len(keys))
	for _, key := range keys {
		old := s.selected[key]
		// A database or role dropped since its entry was created has no name: the OID stands in. A failed lookup
		// keeps the names a selected statement has.
		database, user := strconv.FormatUint(uint64(key.dbid), 10), strconv.FormatUint(uint64(key.userid), 10)
		if old != nil && dbs == nil {
			database, user = old.database, old.user
		}
		if name, ok := dbs[key.dbid]; ok {
			database = name
		}
		if name, ok := users[key.userid]; ok {
			user = name
		}
		if old != nil && old.database == database && old.user == user {
			selected[key] = old
			continue
		}
		// The instrument binds the display names as well as the stable OID labels.
		selected[key] = &selectedStatement{database: database, user: user, values: emptyStatementValues()}
	}
	s.selected = selected
	clear(s.scores)
	s.scoredAt, s.rankedAt = now, now
	c.queueCapture(keys)
}

// statementKey identifies a top-level pg_stat_statements entry.
type statementKey struct {
	userid, dbid uint32
	queryid      int64
}

// statementCounters are an entry's cumulative counters; times in milliseconds, I/O in blocks.
type statementCounters struct {
	calls, plans, rows                           int64
	sharedHit, sharedRead, tempRead, tempWritten int64
	execTime, planTime                           float64
	since                                        float64 // stats_since (1.11+), Unix seconds
}
