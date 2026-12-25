// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// informationSchemaColumns stands for the column lookup of sqlquery.FetchTableColumns, whose text that package owns.
const informationSchemaColumns = "information_schema.COLUMNS"

func newStatementsMock(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	matcher := sqlmock.QueryMatcherFunc(func(expected, actual string) error {
		if expected == informationSchemaColumns {
			if strings.Contains(actual, informationSchemaColumns) {
				return nil
			}
			return fmt.Errorf("query %q is not a column lookup", actual)
		}
		return sqlmock.QueryMatcherEqual.Match(expected, actual)
	})
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(matcher))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db, mock
}

func expectStatementsNotInstalled(t *testing.T, m sqlmock.Sqlmock) {
	mockExpect(t, m, queryStatementExtension(), []byte(" max | block_size | has_info | nspname | untrusted_owner | extversion | server_version | started\n---\n"))
}

// statementFixture holds the psql tables recorded from one PostgreSQL version (testdata/statements/pgNN.txt): a
// small mixed workload after pg_stat_statements_reset(), track_planning on from 13. The source schema and version,
// postmaster start, monitoring role and untrusted owner columns were added to the original recordings. The synthetic
// reset timestamp is a minute before the snapshot.
type statementFixture map[string][]byte

func readStatementFixture(t *testing.T, version string) statementFixture {
	data, err := os.ReadFile("testdata/statements/pg" + version + ".txt")
	require.NoError(t, err)
	fx := make(statementFixture)
	var name string
	for _, line := range strings.SplitAfter(string(data), "\n") {
		if n, ok := strings.CutPrefix(line, "## "); ok {
			name = strings.TrimSpace(n)
			continue
		}
		fx[name] = append(fx[name], line...)
	}
	return fx
}

// rows returns a fixture table as mock rows; edit may replace a numeric cell, and an empty cell is NULL, except for
// untrusted_owner, the only column that holds empty text.
func (fx statementFixture) rows(
	t *testing.T,
	name string,
	edit func(col string, value float64) (float64, bool),
) *sqlmock.Rows {
	cols, cells, err := parseMockTable(fx[name])
	require.NoError(t, err)
	rows := sqlmock.NewRows(cols)
	for _, row := range cells {
		values := make([]driver.Value, len(row))
		for i, v := range row {
			values[i] = v
			if v == "" {
				if cols[i] != "untrusted_owner" {
					values[i] = nil
				}
				continue
			}
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || edit == nil {
				continue
			}
			if f, ok := edit(cols[i], f); ok {
				values[i] = strconv.FormatFloat(f, 'f', -1, 64)
			}
		}
		rows.AddRow(values...)
	}
	return rows
}

func (fx statementFixture) entries(t *testing.T) [][]string {
	_, cells, err := parseMockTable(fx["statements"])
	require.NoError(t, err)
	return cells
}

// statementBump is what every recorded entry adds per read interval in the cycles after the recorded snapshot.
var statementBump = map[string]float64{
	"calls": 2, "exec_time": 5, "plans": 2, "plan_time": 1, "rows": 4,
	"shared_blks_hit": 10, "shared_blks_read": 1, "temp_blks_read": 3, "temp_blks_written": 2,
}

func expectStatementDetection(
	t *testing.T,
	m sqlmock.Sqlmock,
	fx statementFixture,
	schema string,
	extension *sqlmock.Rows,
) {
	t.Helper()
	m.ExpectQuery(queryStatementExtension()).WillReturnRows(extension)
	m.ExpectQuery(informationSchemaColumns).WithArgs(schema, "pg_stat_statements").
		WillReturnRows(fx.rows(t, "columns", nil))
}

// expectStatementFixtureRead expects the snapshot taken step read intervals after the recorded one, with the
// detection queries first when detect is set.
func expectStatementFixtureRead(
	t *testing.T,
	m sqlmock.Sqlmock,
	fx statementFixture,
	src *statementSource,
	step int,
	detect bool,
) {
	if detect {
		expectStatementDetection(t, m, fx, "public", fx.rows(t, "extension", nil))
	}
	expectFacts := func() {
		m.ExpectQuery(queryStatementFacts(src)).
			WillReturnRows(fx.rows(t, "facts", func(col string, v float64) (float64, bool) {
				return v + float64(10*step), col == "now"
			}))
		if src.info != "" {
			m.ExpectQuery(queryStatementEvictions(src)).WillReturnRows(fx.rows(t, "evictions", nil))
		}
	}
	expectFacts()
	entries := fx.rows(t, "statements", func(col string, v float64) (float64, bool) {
		bump, ok := statementBump[col]
		// Planning columns of PostgreSQL 12 are constants of the query, not counters.
		if (col == "plans" || col == "plan_time") && !src.planning {
			ok = false
		}
		return v + float64(step)*bump, ok
	})
	m.ExpectQuery(queryStatements(src)).WillReturnRows(entries)
	expectFacts()
}

func serverStatementSeries(field string) string {
	return seriesKey("queries_"+field, "measure_field", field)
}

func entriesSeries(field string) string {
	return seriesKey("statements_entries_"+field, "measure_field", field)
}

var evictionsSeries = seriesKey("statements_dealloc_evictions", "measure_field", "evictions")

func statementSeries(field, database, dbid, user, userid string, queryid int64) string {
	return seriesKey("statement_"+field, "database", database, "database_oid", dbid, "user", user, "user_oid", userid, "queryid", strconv.FormatInt(queryid, 10),
		"measure_field", field)
}

// statementSeriesOf returns the committed pg_stat_statements series.
func statementSeriesOf(c *Collector) map[string]float64 {
	got := committedSeries(c)
	maps.DeleteFunc(got, func(key string, _ float64) bool {
		return !strings.HasPrefix(key, "queries_") && !strings.HasPrefix(key, "statement")
	})
	return got
}

// assertStatementSeries compares series; NaN (an empty value) equals NaN.
func assertStatementSeries(t *testing.T, want, got map[string]float64, msgAndArgs ...any) {
	t.Helper()
	require.ElementsMatch(t, slices.Collect(maps.Keys(want)), slices.Collect(maps.Keys(got)), msgAndArgs...)
	for key, w := range want {
		g := got[key]
		if math.IsNaN(w) {
			assert.True(t, math.IsNaN(g), "%s: want an empty value, got %v", key, g)
			continue
		}
		assert.InDelta(t, w, g, 1e-9, "%s", key)
	}
}

func publishStatements(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	cc := mustCycleController(t, c.MetricStore())
	cc.BeginCycle()
	c.writeStatementMetrics()
	require.NoError(t, cc.CommitCycleSuccess())
	return statementSeriesOf(c)
}

// TestCollector_StatementColumnSets drives each pg_stat_statements column-set path through detection and two
// snapshots recorded from that PostgreSQL version.
func TestCollector_StatementColumnSets(t *testing.T) {
	const fn, info = `"public"."pg_stat_statements"`, `"public"."pg_stat_statements_info"`
	v13 := statementSource{function: fn, execTime: "total_exec_time", planning: true, max: 5000, blockSize: 8192}
	v14 := v13
	v14.info, v14.toplevel = info, true
	v15 := v14
	v17 := v15
	v17.statsSince = true
	tests := map[string]struct {
		pgVersion  int
		extVersion string
		source     statementSource
	}{
		"12": {pgVersion: 120022, extVersion: "1.7", source: statementSource{function: fn, execTime: "total_time", max: 5000, blockSize: 8192}},
		"13": {pgVersion: 130022, extVersion: "1.8", source: v13},
		"14": {pgVersion: 140019, extVersion: "1.9", source: v14},
		"15": {pgVersion: 150014, extVersion: "1.10", source: v15},
		"16": {pgVersion: 160010, extVersion: "1.10", source: v15},
		"17": {pgVersion: 170006, extVersion: "1.11", source: v17},
		"18": {pgVersion: 180001, extVersion: "1.12", source: v17},
		"19": {pgVersion: 190000, extVersion: "1.13", source: v17},
	}

	for version, test := range tests {
		t.Run(version, func(t *testing.T) {
			test.source.statementSourceID = statementSourceID{
				schema:        "public",
				version:       test.extVersion,
				serverVersion: test.pgVersion,
			}
			fx := readStatementFixture(t, version)
			c := New()
			require.NoError(t, c.Init(context.Background()))
			db, mock := newStatementsMock(t)
			c.db, c.server.version, c.UpdateEvery, c.MaxStatements = db, test.pgVersion, 1, 1
			now := time.Unix(1_800_000_000, 0)

			entries := fx.entries(t)
			n := float64(len(entries))
			var dbid string
			lowest := int64(math.MaxInt64)
			for _, e := range entries {
				dbid = e[1]
				lowest = min(lowest, parseInt(e[2]))
			}

			expectStatementFixtureRead(t, mock, fx, &test.source, 0, true)
			c.collectStatements(now)
			require.NotNil(t, c.stmts.source)
			test.source.started = c.stmts.facts.started
			assert.Equal(t, test.source, *c.stmts.source)
			assertStatementSeries(t, map[string]float64{
				entriesSeries("used"):      n,
				entriesSeries("available"): 5000 - n,
			}, publishStatements(t, c), "first snapshot: a baseline")

			expectStatementFixtureRead(t, mock, fx, &test.source, 1, false)
			expectOwnStatements(t, mock, &test.source)
			mockExpect(t, mock, queryStatementNames([]uint32{uint32(parseInt(dbid))}, []uint32{10}),
				[]byte(" kind | oid | name\n------+-----+------\n database | "+dbid+" | postgres\n user | 10 | postgres\n"))
			c.collectStatements(now.Add(10 * time.Second))

			nan := math.NaN()
			planTime, planLatency := 1.0/10, 0.5
			if !test.source.planning {
				planTime, planLatency = nan, nan
			}
			want := map[string]float64{
				entriesSeries("used"):                                                       n,
				entriesSeries("available"):                                                  5000 - n,
				serverStatementSeries("calls"):                                              2 * n / 10,
				serverStatementSeries("exec_time"):                                          5 * n / 10,
				serverStatementSeries("plan_time"):                                          planTime * n,
				serverStatementSeries("exec_latency"):                                       2.5,
				serverStatementSeries("plan_latency"):                                       planLatency,
				serverStatementSeries("rows"):                                               4 * n / 10,
				statementSeries("calls", "postgres", dbid, "postgres", "10", lowest):        0.2,
				statementSeries("exec_time", "postgres", dbid, "postgres", "10", lowest):    0.5,
				statementSeries("plan_time", "postgres", dbid, "postgres", "10", lowest):    planTime,
				statementSeries("exec_latency", "postgres", dbid, "postgres", "10", lowest): 2.5,
				statementSeries("plan_latency", "postgres", dbid, "postgres", "10", lowest): planLatency,
				statementSeries("rows", "postgres", dbid, "postgres", "10", lowest):         0.4,
				statementSeries("shared_hit", "postgres", dbid, "postgres", "10", lowest):   10 * 8192 / 10.0,
				statementSeries("shared_read", "postgres", dbid, "postgres", "10", lowest):  8192 / 10.0,
				statementSeries("temp_read", "postgres", dbid, "postgres", "10", lowest):    3 * 8192 / 10.0,
				statementSeries("temp_written", "postgres", dbid, "postgres", "10", lowest): 2 * 8192 / 10.0,
			}
			if test.source.info != "" {
				want[evictionsSeries] = 0
			}
			assertStatementSeries(t, want, publishStatements(t, c), "second snapshot")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// stmtRow is one pg_stat_statements entry; queryid nil is NULL.
type stmtRow struct {
	userid, dbid uint32
	queryid      any
	nested       bool
	statementCounters
}

// entry is a top-level entry of role 10 in database 5 that took 1 ms per call.
func entry(queryid, calls int64) stmtRow {
	return stmtRow{userid: 10, dbid: 5, queryid: queryid,
		statementCounters: statementCounters{calls: calls, rows: calls, execTime: float64(calls)}}
}

func (r stmtRow) since(v float64) stmtRow { r.statementCounters.since = v; return r }

// statementHarness drives collectStatements with hand-built snapshots on a clock it controls. The server time of a
// snapshot is the harness clock.
type statementHarness struct {
	t     *testing.T
	c     *Collector
	mock  sqlmock.Sqlmock
	now   time.Time
	facts statementFacts
	// redetected, when set, is the source the next snapshot detects, because its facts do not describe the current one.
	redetected *statementSource
}

var statementSourceV17 = statementSource{
	function: `"public"."pg_stat_statements"`, info: `"public"."pg_stat_statements_info"`, execTime: "total_exec_time",
	planning: true, toplevel: true, statsSince: true, max: 5000, blockSize: 8192,
	statementSourceID: statementSourceID{schema: "public", serverVersion: 170006, version: "1.11"},
}

func newStatementHarness(t *testing.T, src statementSource) *statementHarness {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newStatementsMock(t)
	c.db, c.server.version, c.UpdateEvery, c.MaxStatements = db, 170006, 1, 0
	src.started = "2023-11-14T22:13:20.000000Z"
	c.stmts.source = &src
	h := &statementHarness{t: t, c: c, mock: mock, now: time.Unix(1_800_000_000, 0),
		facts: statementFacts{statementSourceID: src.statementSourceID, roleOID: 10, track: "top", trackPlanning: true, readAllStats: true,
			dealloc:      sql.NullInt64{Int64: 7, Valid: src.info != ""},
			deallocReset: sql.NullFloat64{Float64: 1_799_000_000, Valid: src.info != ""}}}
	c.now = func() time.Time { return h.now }
	t.Cleanup(func() { assert.NoError(t, mock.ExpectationsWereMet()) })
	return h
}

func (h *statementHarness) serverNow() float64 { return float64(h.now.UnixNano()) / 1e9 }

// expectRead expects one snapshot at the harness clock.
func (h *statementHarness) expectRead(rows ...stmtRow) {
	src := h.c.stmts.source
	h.expectFacts(src)
	if h.redetected != nil {
		src, h.redetected = h.redetected, nil
		expectStatementDetection(h.t, h.mock, readStatementFixture(h.t, "17"), src.schema, statementExtensionRow(src, 5000))
		h.expectFacts(src)
	}
	if h.facts.track != "none" {
		if src.entriesOnly() {
			h.mock.ExpectQuery("SELECT count(*) FROM " + src.function + "(false);").
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(len(rows)))
		} else {
			h.mock.ExpectQuery(queryStatements(src)).WillReturnRows(statementMockRows(rows))
		}
		h.expectFacts(src)
	}
}

// expectFacts expects the facts queries for src. Its info view is read only while the facts describe src.
func (h *statementHarness) expectFacts(src *statementSource) {
	h.mock.ExpectQuery(queryStatementFacts(src)).WillReturnRows(h.factsRow())
	if src.info != "" && src.statementSourceID == h.facts.statementSourceID {
		h.mock.ExpectQuery(queryStatementEvictions(src)).WillReturnRows(
			sqlmock.NewRows([]string{"dealloc", "dealloc_reset"}).AddRow(h.facts.dealloc, h.facts.deallocReset))
	}
}

// factsRow returns the harness facts as the facts query's row at the harness clock.
func (h *statementHarness) factsRow() *sqlmock.Rows {
	f := h.facts
	planning := "off"
	if f.trackPlanning {
		planning = "on"
	}
	return sqlmock.NewRows([]string{"track", "track_planning", "now", "read_all_stats", "role_oid",
		"nspname", "untrusted_owner", "extversion", "server_version", "started"}).
		AddRow(f.track, planning, h.serverNow(), f.readAllStats, f.roleOID, f.schema, f.untrustedOwner, f.version, f.serverVersion, f.started)
}

func statementMockRows(rows []stmtRow) *sqlmock.Rows {
	out := sqlmock.NewRows([]string{"userid", "dbid", "queryid", "toplevel", "calls", "exec_time", "plans", "plan_time",
		"rows", "shared_blks_hit", "shared_blks_read", "temp_blks_read", "temp_blks_written", "since"})
	for _, r := range rows {
		out.AddRow(int64(r.userid), int64(r.dbid), r.queryid, !r.nested, r.calls, r.execTime, r.plans, r.planTime,
			r.rows, r.sharedHit, r.sharedRead, r.tempRead, r.tempWritten, r.statementCounters.since)
	}
	return out
}

// expectOwnStatements expects the ranking's read of Netdata's own statements, which returns the given entries.
func expectOwnStatements(t *testing.T, mock sqlmock.Sqlmock, src *statementSource, own ...statementKey) {
	t.Helper()
	table := " userid | dbid | queryid\n---\n"
	for _, k := range own {
		table += fmt.Sprintf(" %d | %d | %d\n", k.userid, k.dbid, k.queryid)
	}
	mockExpect(t, mock, queryOwnStatements(src), []byte(table))
}

// cycle runs one update interval at the harness clock, returns the committed series and advances the clock.
func (h *statementHarness) cycle(advance time.Duration) map[string]float64 {
	h.c.collectStatements(h.now)
	got := publishStatements(h.t, h.c)
	h.now = h.now.Add(advance)
	return got
}

func serverValues(calls, used float64) map[string]float64 {
	return map[string]float64{
		serverStatementSeries("calls"):        calls,
		serverStatementSeries("exec_time"):    calls,
		serverStatementSeries("plan_time"):    0,
		serverStatementSeries("exec_latency"): latency(calls),
		serverStatementSeries("plan_latency"): math.NaN(),
		serverStatementSeries("rows"):         calls,
		entriesSeries("used"):                 used,
		entriesSeries("available"):            5000 - used,
		evictionsSeries:                       0,
	}
}

// latency of entry rows (1 ms per call); empty without calls.
func latency(calls float64) float64 {
	if calls == 0 {
		return math.NaN()
	}
	return 1
}

func emptyServerValues(used float64) map[string]float64 {
	want := serverValues(0, used)
	for key := range want {
		if !strings.HasPrefix(key, "statements_entries") {
			want[key] = math.NaN()
		}
	}
	return want
}

func TestStatementDeltas(t *testing.T) {
	const window = 10 * time.Second
	start := float64(1_800_000_000) // the first snapshot's server time
	tests := map[string]struct {
		statsSince    bool
		first, second []stmtRow
		wantCalls     float64 // per second
		wantUsed      float64
	}{
		"an entry's increase": {
			first: []stmtRow{entry(1, 10)}, second: []stmtRow{entry(1, 15)}, wantCalls: 0.5, wantUsed: 1,
		},
		"a new entry counts its whole value": {
			first: []stmtRow{entry(1, 10)}, second: []stmtRow{entry(1, 10), entry(2, 4)}, wantCalls: 0.4, wantUsed: 2,
		},
		"a reset entry counts its whole value": {
			first: []stmtRow{entry(1, 10)}, second: []stmtRow{entry(1, 3)}, wantCalls: 0.3, wantUsed: 1,
		},
		"a lower counter resets the whole entry": {
			first:     []stmtRow{func() stmtRow { r := entry(1, 10); r.sharedHit = 10; return r }()},
			second:    []stmtRow{func() stmtRow { r := entry(1, 12); r.sharedHit = 5; return r }()},
			wantCalls: 1.2, wantUsed: 1,
		},
		"an absent entry counts nothing": {
			first: []stmtRow{entry(1, 10), entry(2, 5)}, second: []stmtRow{entry(1, 10)}, wantCalls: 0, wantUsed: 1,
		},
		"entries without a queryid and nested entries count only as used": {
			first: []stmtRow{entry(1, 10)},
			second: []stmtRow{entry(1, 10),
				{userid: 11, dbid: 5, queryid: nil, statementCounters: statementCounters{calls: 100}},
				func() stmtRow { r := entry(3, 100); r.nested = true; return r }()},
			wantCalls: 0, wantUsed: 3,
		},
		// pg_stat_statements creates an entry when it parses a statement with constants and hides it until its first
		// call ends, so a first call that runs across a read appears later with an older stats_since.
		"stats_since: a new entry that started before the previous snapshot counts its whole value": {
			statsSince: true,
			first:      []stmtRow{entry(1, 10).since(start - 100)},
			second:     []stmtRow{entry(1, 10).since(start - 100), entry(2, 4).since(start - 1)},
			wantCalls:  0.4, wantUsed: 2,
		},
		"stats_since: a changed stats_since is a reset even when counters grew": {
			statsSince: true,
			first:      []stmtRow{entry(1, 10).since(start - 100)},
			second:     []stmtRow{entry(1, 12).since(start + 2)},
			wantCalls:  1.2, wantUsed: 1,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			src := statementSourceV17
			src.statsSince = test.statsSince
			h := newStatementHarness(t, src)

			h.facts.readAllStats = false // other roles have a masked queryid
			h.expectRead(test.first...)
			h.cycle(window)
			h.expectRead(test.second...)
			assertStatementSeries(t, serverValues(test.wantCalls, test.wantUsed), h.cycle(window))
		})
	}
}

func statementExtensionRow(src *statementSource, maxEntries int) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"max", "block_size", "has_info", "nspname", "untrusted_owner", "extversion", "server_version", "started"}).
		AddRow(maxEntries, 8192, src.info != "", src.schema, src.untrustedOwner, src.version, src.serverVersion, src.started)
}

// statementSourceV17At is statementSourceV17 where and as the facts describe it.
func statementSourceV17At(facts statementFacts) *statementSource {
	src := statementSourceV17
	src.statementSourceID = facts.statementSourceID
	src.function = `"` + facts.schema + `"."pg_stat_statements"`
	src.info = `"` + facts.schema + `"."pg_stat_statements_info"`
	return &src
}

func (h *statementHarness) expectRedetection() { h.redetected = statementSourceV17At(h.facts) }

func TestStatementRebaseline(t *testing.T) {
	tests := map[string]struct {
		change  func(h *statementHarness)
		advance time.Duration // from the second to the third snapshot
	}{
		"a postmaster restart or a reconnect to another server": {
			change: func(h *statementHarness) {
				h.facts.started = "2023-11-14T22:13:20.000001Z"
				// Settings and the extension version can differ: the source is detected again.
				h.expectRedetection()
			},
			advance: 10 * time.Second,
		},
		"a reconnect changes only the backend version": {
			change: func(h *statementHarness) {
				h.facts.serverVersion = 180001
				h.expectRedetection()
			},
			advance: 10 * time.Second,
		},
		"the extension moves to another schema": {
			change: func(h *statementHarness) {
				// Its old names can belong to another user's objects now: neither is read again.
				h.facts.schema = "stats"
				h.expectRedetection()
			},
			advance: 10 * time.Second,
		},
		"pg_read_all_stats granted": {
			change:  func(h *statementHarness) { h.facts.readAllStats = !h.facts.readAllStats },
			advance: 10 * time.Second,
		},
		"a window longer than three read intervals": {
			advance: 31 * time.Second,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := newStatementHarness(t, statementSourceV17)
			h.expectRead(entry(1, 10))
			h.cycle(10 * time.Second)
			h.expectRead(entry(1, 20))
			assertStatementSeries(t, serverValues(1, 1), h.cycle(test.advance))

			if test.change != nil {
				test.change(h)
			}
			h.expectRead(entry(1, 1000))
			assertStatementSeries(t, emptyServerValues(1), h.cycle(10*time.Second), "the window is a new baseline")
			assert.Equal(t, statementSourceV17At(h.facts), h.c.stmts.source)

			h.expectRead(entry(1, 1010))
			assertStatementSeries(t, serverValues(1, 1), h.cycle(10*time.Second), "the next window")
		})
	}
}

func TestStatementReadFailures(t *testing.T) {
	t.Run("a failed read empties the values and is retried at the next update interval", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.expectRead(entry(1, 10))
		h.cycle(10 * time.Second)
		h.expectRead(entry(1, 20))
		assertStatementSeries(t, serverValues(1, 1), h.cycle(10*time.Second))

		h.mock.ExpectQuery(queryStatementFacts(h.c.stmts.source)).WillReturnError(errors.New("timeout"))
		assertStatementSeries(t, emptyServerValues(math.NaN()), h.cycle(time.Second), "failed read: gaps, charts kept")

		h.expectRead(entry(1, 31))
		assertStatementSeries(t, serverValues(1, 1), h.cycle(time.Second), "retry: an 11 s window")
	})

	t.Run("repeated failures fall back to the read interval", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.expectRead(entry(1, 10))
		h.cycle(10 * time.Second)
		h.mock.ExpectQuery(queryStatementFacts(h.c.stmts.source)).WillReturnError(errors.New("timeout"))
		h.cycle(time.Second)
		h.mock.ExpectQuery(queryStatementFacts(h.c.stmts.source)).WillReturnError(errors.New("timeout"))
		h.cycle(time.Second)
		for range 9 {
			h.cycle(time.Second) // no read until 10 s after the second failure
		}
		h.expectRead(entry(1, 31))
		assertStatementSeries(t, serverValues(1, 1), h.cycle(time.Second), "a 21 s window since the last snapshot")
	})

	t.Run("a read that fails mid-rows is discarded whole", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.expectRead(entry(1, 10), entry(2, 10))
		h.cycle(10 * time.Second)

		h.expectReadRows(statementMockRows([]stmtRow{entry(1, 20), entry(2, 20)}).
			RowError(1, errors.New("connection reset")))
		assertStatementSeries(t, map[string]float64{entriesSeries("used"): math.NaN(),
			entriesSeries("available"): math.NaN()}, h.cycle(time.Second), "only the baseline's family is written")

		// The retry compares with the last complete snapshot, not with the partial one.
		h.expectRead(entry(1, 21), entry(2, 21))
		assertStatementSeries(t, serverValues(2, 2), h.cycle(10*time.Second), "an 11 s window")
	})

	t.Run("rows of a read that fails mid-rows do not count toward the ranking", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.c.MaxStatements = 1
		names := []byte(" kind | oid | name\n---\n database | 5 | app\n user | 10 | alice\n")
		h.expectRead(entry(1, 10), entry(2, 10))
		h.cycle(10 * time.Second)
		h.expectRead(entry(1, 30), entry(2, 20))
		expectOwnStatements(t, h.mock, h.c.stmts.source)
		mockExpect(t, h.mock, queryStatementNames([]uint32{5}, []uint32{10}), names)
		h.cycle(10 * time.Second) // the first ranking selects entry 1

		h.expectReadRows(statementMockRows([]stmtRow{entry(2, 50), entry(1, 60)}).
			RowError(1, errors.New("connection reset")))
		h.cycle(time.Second)
		h.expectRead(entry(1, 55), entry(2, 50))
		h.cycle(10 * time.Second)

		// Entry 1 spent 25 ms and entry 2 30 ms since the last complete read: entry 1 keeps its place unless entry 2's
		// 30 ms are counted twice.
		h.c.stmts.rankedAt = h.now.Add(-statementRankEvery)
		h.expectRead(entry(1, 55), entry(2, 50))
		expectOwnStatements(t, h.mock, h.c.stmts.source)
		mockExpect(t, h.mock, queryStatementNames([]uint32{5}, []uint32{10}), names)
		h.cycle(10 * time.Second)
		assert.Equal(t, []statementKey{{userid: 10, dbid: 5, queryid: 1}}, slices.Collect(maps.Keys(h.c.stmts.selected)))
	})

	t.Run("a read that fails mid-rows keeps the scoring period", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.c.MaxStatements = 1
		names := []byte(" kind | oid | name\n---\n database | 5 | app\n user | 10 | alice\n")
		h.expectRead(entry(1, 10), entry(2, 10))
		h.cycle(10 * time.Second)
		h.expectRead(entry(1, 20), entry(2, 10))
		expectOwnStatements(t, h.mock, h.c.stmts.source)
		mockExpect(t, h.mock, queryStatementNames([]uint32{5}, []uint32{10}), names)
		h.cycle(10 * time.Second) // the first ranking selects entry 1, which then goes idle
		for range 29 {
			h.expectRead(entry(1, 20), entry(2, 10))
			h.cycle(10 * time.Second)
		}

		h.expectReadRows(statementMockRows([]stmtRow{entry(1, 20), entry(2, 11)}).
			RowError(1, errors.New("connection reset")))
		h.cycle(time.Second)
		// The retry ranks: entry 2's 1 ms over the 301 s since the last ranking stays below the floor that keeps
		// idle entry 1; over the 1 s since the failure it would replace it.
		h.expectRead(entry(1, 20), entry(2, 11))
		expectOwnStatements(t, h.mock, h.c.stmts.source)
		mockExpect(t, h.mock, queryStatementNames([]uint32{5}, []uint32{10}), names)
		h.cycle(10 * time.Second)
		assert.Equal(t, []statementKey{{userid: 10, dbid: 5, queryid: 1}}, slices.Collect(maps.Keys(h.c.stmts.selected)))
	})

	t.Run("a failed read of Netdata's own statements ranks with the last list read", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.c.MaxStatements = 1
		names := []byte(" kind | oid | name\n---\n database | 5 | app\n user | 10 | alice\n")
		own := statementKey{userid: 10, dbid: 5, queryid: -1}
		h.expectRead(entry(-1, 10), entry(2, 10))
		h.cycle(10 * time.Second)
		h.expectRead(entry(-1, 30), entry(2, 20))
		expectOwnStatements(t, h.mock, h.c.stmts.source, own)
		mockExpect(t, h.mock, queryStatementNames([]uint32{5}, []uint32{10}), names)
		h.cycle(10 * time.Second)
		assert.Equal(t, []statementKey{{userid: 10, dbid: 5, queryid: 2}}, slices.Collect(maps.Keys(h.c.stmts.selected)),
			"Netdata's statement spent more time but takes no slot")

		h.c.stmts.rankedAt = h.now.Add(-statementRankEvery)
		rankedAt := h.now
		h.expectRead(entry(-1, 60), entry(2, 30))
		h.mock.ExpectQuery(queryOwnStatements(h.c.stmts.source)).WillReturnError(errors.New("timeout"))
		mockExpect(t, h.mock, queryStatementNames([]uint32{5}, []uint32{10}), names)
		h.cycle(10 * time.Second)
		assert.Equal(t, []statementKey{{userid: 10, dbid: 5, queryid: 2}}, slices.Collect(maps.Keys(h.c.stmts.selected)),
			"the last list still leaves Netdata's statement out")
		assert.Equal(t, rankedAt, h.c.stmts.rankedAt, "the next read of the texts waits for the next ranking")
	})

	t.Run("a job that never read Netdata's own statements ranks without the list", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.c.MaxStatements = 1
		h.expectRead(entry(1, 10))
		h.cycle(10 * time.Second)
		h.expectRead(entry(1, 20))
		h.mock.ExpectQuery(queryOwnStatements(h.c.stmts.source)).WillReturnError(errors.New("character not in LATIN1"))
		mockExpect(t, h.mock, queryStatementNames([]uint32{5}, []uint32{10}),
			[]byte(" kind | oid | name\n---\n database | 5 | app\n user | 10 | alice\n"))
		h.cycle(10 * time.Second)
		assert.Equal(t, []statementKey{{userid: 10, dbid: 5, queryid: 1}}, slices.Collect(maps.Keys(h.c.stmts.selected)))
	})

	goneErrors := map[string]*pgconn.PgError{
		"the function is gone": {Code: sqlStateUndefinedFunction, Message: "function does not exist"},
		"the schema is gone":   {Code: sqlStateInvalidSchemaName, Message: "schema does not exist"},
		// PostgreSQL 13 and earlier, restarted without the library in shared_preload_libraries.
		"the settings are gone": {Code: sqlStateUndefinedObject, Message: "unrecognized configuration parameter"},
	}
	for name, pgErr := range goneErrors {
		t.Run(name+": the source is detected again after five minutes", func(t *testing.T) {
			h := newStatementHarness(t, statementSourceV17)
			h.expectRead(entry(1, 10))
			h.cycle(10 * time.Second)
			h.expectRead(entry(1, 20))
			h.cycle(10 * time.Second)

			h.mock.ExpectQuery(queryStatementFacts(h.c.stmts.source)).WillReturnError(pgErr)
			assert.Empty(t, h.cycle(statementDetectEvery-time.Second), "nothing is written: the charts expire")
			assert.Nil(t, h.c.stmts.source)

			assert.Empty(t, h.cycle(time.Second), "no detection before five minutes")
			expectStatementsNotInstalled(t, h.mock)
			assert.Empty(t, h.cycle(time.Second))
		})
	}
}

func TestStatementUntrustedOwner(t *testing.T) {
	expectDetectionOnly := func(h *statementHarness, owner string) {
		src := statementSourceV17At(h.facts)
		src.untrustedOwner = owner
		h.mock.ExpectQuery(queryStatementExtension()).WillReturnRows(statementExtensionRow(src, 5000))
	}

	// The expected queries are complete: nothing reads the extension's own objects while its owner is untrusted.
	h := newStatementHarness(t, statementSourceV17)
	h.expectRead(entry(1, 10))
	h.cycle(10 * time.Second)
	h.expectRead(entry(1, 20))
	assertStatementSeries(t, serverValues(1, 1), h.cycle(10*time.Second))

	src := h.c.stmts.source
	h.facts.untrustedOwner = "app"
	h.mock.ExpectQuery(queryStatementFacts(src)).WillReturnRows(h.factsRow())
	expectDetectionOnly(h, "app")
	assert.Empty(t, h.cycle(statementDetectEvery), "nothing is written: the charts expire")
	assert.Nil(t, h.c.stmts.source)

	expectDetectionOnly(h, "app")
	assert.Empty(t, h.cycle(10*time.Second), "the owner is checked again after five minutes")
	assert.Nil(t, h.c.stmts.source)
}

func TestStatementSnapshotBoundaries(t *testing.T) {
	const window = 10 * time.Second
	t.Run("reset between facts and entries counts post-reset work once", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.expectRead(entry(1, 100))
		h.cycle(window)
		h.expectRead(entry(1, 110))
		assertStatementSeries(t, serverValues(1, 1), h.cycle(window))

		h.expectReadRows(statementMockRows([]stmtRow{entry(1, 20)}))
		h.facts.deallocReset.Float64 = h.serverNow()
		h.facts.dealloc.Int64 = 0
		h.expectFacts(h.c.stmts.source)
		assertStatementSeries(t, emptyServerValues(math.NaN()), h.cycle(time.Second))

		h.expectRead(entry(1, 25))
		assertStatementSeries(t, serverValues(25.0/11, 1), h.cycle(window))
		h.expectRead(entry(1, 30))
		assertStatementSeries(t, serverValues(0.5, 1), h.cycle(window))
	})

	t.Run("newly visible rows never publish other roles' lifetime counters", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.facts.readAllStats = false
		foreign := entry(2, 1000)
		foreign.userid = 11
		hidden := foreign
		hidden.queryid = nil
		h.expectRead(entry(1, 100), hidden)
		h.cycle(window)
		h.expectRead(entry(1, 110), hidden)
		assertStatementSeries(t, serverValues(1, 2), h.cycle(window))

		// The statement function saw a grant after the first facts query. Its own rows expose the mismatch
		// even if the grant is revoked again before a closing facts query could see it.
		h.expectReadRows(statementMockRows([]stmtRow{entry(1, 111), foreign}))
		assertStatementSeries(t, emptyServerValues(math.NaN()), h.cycle(time.Second))
		h.facts.readAllStats = true
		h.expectRead(entry(1, 112), foreign)
		assertStatementSeries(t, emptyServerValues(2), h.cycle(window))
		h.expectRead(entry(1, 122), foreign)
		assertStatementSeries(t, serverValues(1, 2), h.cycle(window))
	})

	t.Run("a change of backend version during the scan discards the rows", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.expectRead(entry(1, 100))
		h.cycle(window)
		h.expectReadRows(statementMockRows([]stmtRow{entry(1, 1000)}))
		h.facts.serverVersion = 180001
		h.expectFacts(h.c.stmts.source)
		assertStatementSeries(t, map[string]float64{entriesSeries("used"): math.NaN(),
			entriesSeries("available"): math.NaN()}, h.cycle(time.Second))
		h.expectRedetection()
		h.expectRead(entry(1, 1000))
		h.cycle(window)
		h.expectRead(entry(1, 1010))
		assertStatementSeries(t, serverValues(1, 1), h.cycle(window))
	})

	t.Run("failed closing facts discard a complete row scan", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.expectRead(entry(1, 100))
		h.cycle(window)
		h.expectReadRows(statementMockRows([]stmtRow{entry(1, 110)}))
		h.mock.ExpectQuery(queryStatementFacts(h.c.stmts.source)).WillReturnError(errors.New("timeout"))
		assertStatementSeries(t, map[string]float64{entriesSeries("used"): math.NaN(),
			entriesSeries("available"): math.NaN()}, h.cycle(time.Second))
		h.expectRead(entry(1, 111))
		assertStatementSeries(t, serverValues(1, 1), h.cycle(window))
	})
}

func TestStatementReconnectDuringFirstDetection(t *testing.T) {
	// Both servers have SQL extension 1.8. Only the PostgreSQL 14 server can have indistinguishable nested entries.
	fx := readStatementFixture(t, "13")
	src := statementSource{statementSourceID: statementSourceID{schema: "public", version: "1.8", serverVersion: 130022},
		function: `"public"."pg_stat_statements"`, execTime: "total_exec_time", planning: true}
	h := newStatementHarness(t, src)
	old := src
	old.statementSourceID = h.facts.statementSourceID
	h.c.stmts.source = nil
	h.facts.serverVersion = 140019 // same startup timestamp and installed extension version
	src.statementSourceID = h.facts.statementSourceID
	expectStatementDetection(t, h.mock, fx, "public", statementExtensionRow(&old, 5000))
	h.expectFacts(&old)
	expectStatementDetection(t, h.mock, fx, "public", statementExtensionRow(&src, 1000))
	h.expectFacts(&src)
	h.mock.ExpectQuery("SELECT count(*) FROM " + src.function + "(false);").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	h.expectFacts(&src)
	want := map[string]float64{entriesSeries("used"): 2, entriesSeries("available"): 998}
	assertStatementSeries(t, want, h.cycle(10*time.Second))
	h.expectRead(entry(1, 1000), entry(1, 5))
	assertStatementSeries(t, want, h.cycle(10*time.Second), "the new server stays in entries-only mode")
}

func TestStatementUpgradeBaseline(t *testing.T) {
	const window = 10 * time.Second
	old := statementSourceV17
	old.version, old.info, old.statsSince, old.toplevel = "1.8", "", false, false
	h := newStatementHarness(t, old)
	for range 2 {
		h.expectRead(entry(1, 1000), entry(1, 5))
		assertStatementSeries(t, map[string]float64{entriesSeries("used"): 2, entriesSeries("available"): 4998},
			h.cycle(window), "old SQL hides part of each entry's key on a modern backend")
	}

	// A restart preserves counters. The first query uses the cached 1.8 projection, which cannot report a reset time.
	h.facts.started = "2023-11-14T22:13:20.000001Z"
	h.facts.version = "1.11"
	h.facts.dealloc = sql.NullInt64{Int64: 7, Valid: true}
	h.facts.deallocReset = sql.NullFloat64{Float64: h.serverNow() - 500, Valid: true}
	h.expectRedetection()
	h.expectRead(entry(1, 1000))
	assertStatementSeries(t, map[string]float64{entriesSeries("used"): 1, entriesSeries("available"): 4999}, h.cycle(window))
	h.expectRead(entry(1, 1010))
	assertStatementSeries(t, serverValues(1, 1), h.cycle(window), "only the ten calls since the new baseline")
}

// expectReadRows expects one snapshot at the harness clock that returns rows.
func (h *statementHarness) expectReadRows(rows *sqlmock.Rows) {
	src := h.c.stmts.source
	h.expectFacts(src)
	h.mock.ExpectQuery(queryStatements(src)).WillReturnRows(rows)
}

func TestStatementTrackSettings(t *testing.T) {
	t.Run("track = none writes nothing and reads no entries", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.expectRead(entry(1, 10))
		h.cycle(10 * time.Second)
		h.expectRead(entry(1, 20))
		h.cycle(10 * time.Second)

		h.facts.track = "none"
		h.expectRead()
		assert.Empty(t, h.cycle(10*time.Second))

		h.facts.track = "top"
		h.expectRead(entry(1, 30))
		assertStatementSeries(t, map[string]float64{entriesSeries("used"): 1, entriesSeries("available"): 4999},
			h.cycle(10*time.Second), "a new baseline")
	})

	t.Run("track = all without toplevel writes no server totals", func(t *testing.T) {
		src := statementSourceV17
		src.toplevel, src.statsSince, src.info, src.serverVersion = false, false, "", 130022
		h := newStatementHarness(t, src)
		h.facts.track = "all"
		h.c.MaxStatements = 1
		h.expectRead(entry(1, 10))
		h.cycle(10 * time.Second)
		h.expectRead(entry(1, 20))
		expectOwnStatements(t, h.mock, h.c.stmts.source)
		mockExpect(t, h.mock, queryStatementNames([]uint32{5}, []uint32{10}),
			[]byte(" kind | oid | name\n---\n database | 5 | app\n user | 10 | alice\n"))
		got := h.cycle(10 * time.Second)
		assert.Equal(t, 1.0, got[entriesSeries("used")])
		assert.NotContains(t, got, serverStatementSeries("calls"))
		assert.Equal(t, 1.0, got[statementSeries("calls", "app", "5", "alice", "10", 1)])
	})

	t.Run("a switch from track = all to top without toplevel starts a new baseline", func(t *testing.T) {
		src := statementSourceV17
		src.toplevel, src.statsSince, src.info, src.serverVersion = false, false, "", 130022
		h := newStatementHarness(t, src)
		h.facts.track = "all"
		h.expectRead(entry(1, 10), entry(2, 10))
		h.cycle(10 * time.Second)
		h.expectRead(entry(1, 20), entry(2, 20))
		h.cycle(10 * time.Second)

		// Entry 2 is nested: top stops counting it, but the window still holds its calls from before the switch.
		h.facts.track = "top"
		h.expectRead(entry(1, 30), entry(2, 25))
		assertStatementSeries(t, map[string]float64{entriesSeries("used"): 2, entriesSeries("available"): 4998},
			h.cycle(10*time.Second), "a new baseline: no server totals for the mixed window")

		want := serverValues(1, 2)
		delete(want, evictionsSeries)
		h.expectRead(entry(1, 40), entry(2, 25))
		assertStatementSeries(t, want, h.cycle(10*time.Second), "the next window")
	})
}

// TestStatementFullReset covers pg_stat_statements_reset() removing every entry, which sets a new stats_reset.
func TestStatementFullReset(t *testing.T) {
	t.Run("the evictions count restarts", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.expectRead(entry(1, 10))
		h.cycle(10 * time.Second)
		h.facts.dealloc.Int64 = 9
		h.expectRead(entry(1, 20))
		assert.InDelta(t, 0.2, h.cycle(10 * time.Second)[evictionsSeries], 1e-9, "two evictions in 10 s")

		h.facts.dealloc.Int64, h.facts.deallocReset.Float64 = 3, h.serverNow()-5
		h.expectRead(entry(1, 4))
		assert.InDelta(t, 0.3, h.cycle(10 * time.Second)[evictionsSeries], 1e-9, "the evictions since the reset")

		h.facts.dealloc.Int64 = 4
		h.expectRead(entry(1, 14))
		assert.InDelta(t, 0.1, h.cycle(10 * time.Second)[evictionsSeries], 1e-9, "the next window")
	})

	t.Run("an entry that regrows past its old counters counts its whole value before 1.11", func(t *testing.T) {
		src := statementSourceV17
		src.statsSince = false
		h := newStatementHarness(t, src)
		h.expectRead(entry(1, 2))
		h.cycle(10 * time.Second)
		h.expectRead(entry(1, 3))
		h.cycle(10 * time.Second)

		h.facts.dealloc.Int64, h.facts.deallocReset.Float64 = 0, h.serverNow()-5
		h.expectRead(entry(1, 5))
		assertStatementSeries(t, serverValues(0.5, 1), h.cycle(10*time.Second), "five calls since the reset")
	})
}

func TestStatementValuesHeldBetweenReads(t *testing.T) {
	h := newStatementHarness(t, statementSourceV17)
	h.expectRead(entry(1, 10))
	h.cycle(10 * time.Second)
	h.expectRead(entry(1, 20))
	want := serverValues(1, 1)
	assertStatementSeries(t, want, h.cycle(time.Second))
	for i := range 9 {
		assertStatementSeries(t, want, h.cycle(time.Second), "cycle %d without a read", i+1)
	}
	h.expectRead(entry(1, 40))
	assertStatementSeries(t, serverValues(2, 1), h.cycle(time.Second))
}

func TestStatementRanking(t *testing.T) {
	key := func(queryid int64) statementKey { return statementKey{userid: 10, dbid: 5, queryid: queryid} }
	names := []byte(" kind | oid | name\n---\n database | 5 | app\n user | 10 | alice\n")
	tests := map[string]struct {
		limit    int64
		scores   map[int64]float64 // milliseconds in the 100 s since the last ranking
		absent   []int64           // entries no longer in pg_stat_statements
		own      []int64           // Netdata's own statements
		selected []int64
		want     []int64
	}{
		"the most time wins, ties by identity": {
			limit: 2, scores: map[int64]float64{1: 100, 2: 300, 3: 100}, want: []int64{1, 2},
		},
		"a selected statement keeps its place against up to twice its time": {
			limit: 1, scores: map[int64]float64{1: 100, 2: 199}, selected: []int64{1}, want: []int64{1},
		},
		"a selected statement yields to more than twice its time": {
			limit: 1, scores: map[int64]float64{1: 100, 2: 201}, selected: []int64{1}, want: []int64{2},
		},
		"an idle selected statement stays against near-idle ones": {
			limit: 1, scores: map[int64]float64{2: 0.5}, selected: []int64{1}, want: []int64{1},
		},
		"a statement without time takes no slot": {
			limit: 3, scores: map[int64]float64{1: 100, 2: 0}, want: []int64{1},
		},
		"a selected statement gone from pg_stat_statements drops": {
			limit: 1, scores: map[int64]float64{2: 1}, selected: []int64{1}, absent: []int64{1}, want: []int64{2},
		},
		"Netdata's own statements take no slot": {
			limit: 2, scores: map[int64]float64{1: 300, 2: 100, 3: 50}, own: []int64{1}, want: []int64{2, 3},
		},
		"a selected statement that is Netdata's own drops": {
			limit: 1, scores: map[int64]float64{1: 100, 2: 1}, selected: []int64{1}, own: []int64{1}, want: []int64{2},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := newStatementHarness(t, statementSourceV17)
			s := &h.c.stmts
			h.c.MaxStatements = test.limit
			for _, q := range []int64{1, 2, 3} {
				if !slices.Contains(test.absent, q) {
					s.cur[key(q)] = statementCounters{}
				}
			}
			for q, ms := range test.scores {
				s.scores[key(q)] = ms
			}
			for _, q := range test.selected {
				s.selected[key(q)] = &selectedStatement{database: "app", user: "alice"}
			}
			s.scoredAt = h.now.Add(-100 * time.Second)
			if len(test.want) > 0 {
				mockExpect(t, h.mock, queryStatementNames([]uint32{5}, []uint32{10}), names)
			}

			own := make(map[statementKey]bool)
			for _, q := range test.own {
				own[key(q)] = true
			}
			h.c.rankStatements(h.now, own)
			got := slices.SortedFunc(maps.Keys(s.selected), func(a, b statementKey) int {
				return cmp.Compare(a.queryid, b.queryid)
			})
			var want []statementKey
			for _, q := range test.want {
				want = append(want, key(q))
			}
			assert.Equal(t, want, got)
			assert.Empty(t, s.scores, "scores restart at each ranking")
		})
	}
}

func TestStatementNames(t *testing.T) {
	key := statementKey{userid: 10, dbid: 5, queryid: 1}
	h := newStatementHarness(t, statementSourceV17)
	s := &h.c.stmts
	h.c.MaxStatements = 1
	s.cur[key], s.scores[key] = statementCounters{}, 1
	rank := func(names []byte, err error) *selectedStatement {
		q := queryStatementNames([]uint32{5}, []uint32{10})
		if err != nil {
			h.mock.ExpectQuery(q).WillReturnError(err)
		} else {
			mockExpect(t, h.mock, q, names)
		}
		s.scores[key] = 1
		h.c.rankStatements(h.now, nil)
		return s.selected[key]
	}

	first := rank([]byte(" kind | oid | name\n---\n user | 10 | alice\n"), nil)
	assert.Equal(t, [2]string{"5", "alice"}, [2]string{first.database, first.user},
		"a dropped database: its OID stands in")
	assert.Same(t, first, rank(nil, errors.New("timeout")), "a failed lookup keeps the names")
	renamed := rank([]byte(" kind | oid | name\n---\n database | 5 | app\n user | 10 | alice\n"), nil)
	assert.NotSame(t, first, renamed, "new display names need an instrument with updated labels")
	assert.Equal(t, [2]string{"app", "alice"}, [2]string{renamed.database, renamed.user})
}

func TestStatementCharts(t *testing.T) {
	h := newStatementHarness(t, statementSourceV17)
	h.c.MaxStatements = 1
	renderer := newChartRenderer()
	h.expectRead(entry(1, 10))
	h.cycle(10 * time.Second)
	h.expectRead(entry(1, 20), entry(2, 30))
	expectOwnStatements(t, h.mock, h.c.stmts.source)
	mockExpect(t, h.mock, queryStatementNames([]uint32{5}, []uint32{10}),
		[]byte(" kind | oid | name\n---\n database | 5 | app\n user | 10 | alice\n"))
	h.cycle(time.Second)

	type dim struct {
		chart, name string
		empty       bool
	}
	var got []dim
	labels := map[string]map[string]string{}
	for _, ch := range renderer.plan(t, h.c) {
		labels[ch.Context] = ch.Labels
		for _, d := range ch.Dims {
			got = append(got, dim{ch.Context, d.Name, d.Value == nil})
		}
	}
	assert.ElementsMatch(t, []dim{
		{"postgres.queries_rate", "completed", false},
		{"postgres.queries_time", "execution", false},
		{"postgres.queries_time", "planning", false},
		{"postgres.queries_latency", "execution", false},
		{"postgres.queries_latency", "planning", true},
		{"postgres.queries_rows_rate", "rows", false},
		{"postgres.statements_entries_count", "used", false},
		{"postgres.statements_entries_count", "available", false},
		{"postgres.statements_evictions_rate", "evictions", false},
		{"postgres.statement_calls_rate", "calls", false},
		{"postgres.statement_time", "execution", false},
		{"postgres.statement_time", "planning", false},
		{"postgres.statement_latency", "execution", false},
		{"postgres.statement_latency", "planning", true},
		{"postgres.statement_rows_rate", "rows", false},
		{"postgres.statement_shared_io_rate", "hit", false},
		{"postgres.statement_shared_io_rate", "read", false},
		{"postgres.statement_temp_io_rate", "read", false},
		{"postgres.statement_temp_io_rate", "written", false},
	}, got)
	assert.Equal(t, map[string]string{"database": "app", "database_oid": "5", "user": "alice", "user_oid": "10", "queryid": "2"},
		labels["postgres.statement_calls_rate"], "entry 2 spent the most time; no measure_field label")
	assert.Empty(t, labels["postgres.queries_rate"])
}

func TestStatementsOff(t *testing.T) {
	t.Run("max_statements 0 charts no statement and resolves no names", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.expectRead(entry(1, 10))
		h.cycle(10 * time.Second)
		h.expectRead(entry(1, 20))
		assertStatementSeries(t, serverValues(1, 1), h.cycle(10*time.Second))
	})
	t.Run("PostgreSQL before 10 is not read", func(t *testing.T) {
		h := newStatementHarness(t, statementSourceV17)
		h.c.server.version = 90600
		assert.Empty(t, h.cycle(10*time.Second))
	})
}
