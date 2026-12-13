// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// getTableMetrics and getIndexMetrics place owner-less details directly in the maps.
func (c *Collector) getTableMetrics(name, db, schema string) *tableMetrics {
	key := tableKey{db: db, schema: schema, name: name}
	if c.mx.tables[key] == nil {
		c.mx.tables[key] = &tableMetrics{db: db, schema: schema, name: name}
	}
	return c.mx.tables[key]
}

func (c *Collector) getIndexMetrics(name, table, db, schema string) *indexMetrics {
	key := indexKey{db: db, schema: schema, table: table, name: name}
	if c.mx.indexes[key] == nil {
		c.mx.indexes[key] = &indexMetrics{db: db, schema: schema, table: table, name: name}
	}
	return c.mx.indexes[key]
}

func activityRows(values ...relationActivity) map[uint32]relationActivity {
	rows := make(map[uint32]relationActivity, len(values))
	for _, value := range values {
		rows[value.oid] = value
	}
	return rows
}

func activity(oid uint32, name string, counters ...int64) relationActivity {
	a := relationActivity{oid: oid, tableOID: oid, database: "db", schema: "public", name: name}
	copy(a.counters[:], counters)
	return a
}

func TestRelationSelection(t *testing.T) {
	tests := map[string]struct {
		before, after map[uint32]relationActivity
		retained      []uint32
		statsReset    bool
		want          uint32
	}{
		"recent activity beats history":       {before: activityRows(activity(1, "historical", 100000), activity(2, "active", 0)), after: activityRows(activity(1, "historical", 100000), activity(2, "active", 1)), want: 2},
		"all five row counters contribute":    {before: activityRows(activity(1, "a", 0), activity(2, "b", 0)), after: activityRows(activity(1, "a", 4), activity(2, "b", 1, 1, 1, 1, 1)), want: 2},
		"reset invalidates whole vector":      {before: activityRows(activity(1, "a", 100, 100), activity(2, "b", 0)), after: activityRows(activity(1, "a", 1000, 99), activity(2, "b", 1)), want: 2},
		"new object has no lifetime activity": {before: activityRows(activity(1, "a", 0)), after: activityRows(activity(1, "a", 1), activity(2, "b", 100000)), want: 1},
		"rename starts new baseline":          {before: activityRows(activity(1, "a", 0), activity(2, "b", 0)), after: activityRows(activity(1, "renamed", 100000), activity(2, "b", 1)), want: 2},
		"database reset starts new baseline":  {before: activityRows(activity(1, "a", 0), activity(2, "b", 0)), after: activityRows(activity(1, "a", 1), activity(2, "b", 100000)), statsReset: true, want: 1},
		"equal activity keeps membership":     {before: activityRows(activity(1, "a", 0), activity(2, "b", 0)), after: activityRows(activity(1, "a", 0), activity(2, "b", 0)), retained: []uint32{2}, want: 2},
		"selected keeps place below twice":    {before: activityRows(activity(1, "a", 0), activity(2, "b", 0)), after: activityRows(activity(1, "a", 100), activity(2, "b", 150)), retained: []uint32{1}, want: 1},
		"more than twice replaces selected":   {before: activityRows(activity(1, "a", 0), activity(2, "b", 0)), after: activityRows(activity(1, "a", 100), activity(2, "b", 250)), retained: []uint32{1}, want: 2},
		"idle selected stays against trickle": {before: activityRows(activity(1, "a", 0), activity(2, "b", 0)), after: activityRows(activity(1, "a", 0), activity(2, "b", 17)), retained: []uint32{1}, want: 1},
		"idle selected yields to activity":    {before: activityRows(activity(1, "a", 0), activity(2, "b", 0)), after: activityRows(activity(1, "a", 0), activity(2, "b", 35)), retained: []uint32{1}, want: 2},
		"large integer delta stays precise":   {before: activityRows(activity(1, "a", 1<<60), activity(2, "b", 1<<60)), after: activityRows(activity(1, "a", (1<<60)+1), activity(2, "b", (1<<60)+2)), want: 2},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			s := relationSelection{observed: now, previous: test.before, selected: make(map[uint32]relationActivity)}
			for _, oid := range test.retained {
				s.selected[oid] = test.before[oid]
			}
			s.choose(test.after, test.statsReset, now.Add(17*time.Second), 1, false)
			assert.Equal(t, []uint32{test.want}, s.oids())
		})
	}
}

func TestRelationSelectionWarmup(t *testing.T) {
	now := time.Unix(1000, 0)
	rows := activityRows(activity(1, "a", 1000), activity(2, "b", 0))
	var oversized relationSelection
	oversized.choose(rows, false, now, 1, false)
	assert.Empty(t, oversized.selected)
	assert.False(t, oversized.warmed)
	oversized.choose(activityRows(activity(1, "a", 1000), activity(2, "b", 5)), false, now.Add(time.Second), 1, false)
	assert.Equal(t, []uint32{2}, oversized.oids())
	assert.True(t, oversized.warmed)
	var small relationSelection
	small.choose(rows, false, now, 2, false)
	assert.Len(t, small.selected, 2)
	assert.True(t, small.warmed)
	var largeLimit relationSelection
	largeLimit.choose(rows, false, now, 1<<40, false)
	assert.Len(t, largeLimit.selected, 2)
	assert.True(t, largeLimit.warmed)
}

func TestIndexSelectionBySize(t *testing.T) {
	sized := func(sizes ...int64) map[uint32]relationActivity {
		rows := make(map[uint32]relationActivity, len(sizes))
		for i, size := range sizes {
			oid := uint32(i + 1)
			rows[oid] = relationActivity{oid: oid, tableOID: 100, database: "db", schema: "public", table: "t", name: fmt.Sprint("i", oid), size: size}
		}
		return rows
	}
	now := time.Unix(1000, 0)
	var s relationSelection
	// Size needs no second observation, even in an oversized database.
	s.choose(sized(100, 300, 200), false, now, 2, true)
	assert.Equal(t, []uint32{2, 3}, s.oids())
	assert.True(t, s.warmed)
	assert.Nil(t, s.previous)
	// Index 1 grows past selected index 3 (200) but not past twice its size.
	s.choose(sized(350, 300, 200), false, now.Add(relationRefreshEvery), 2, true)
	assert.Equal(t, []uint32{2, 3}, s.oids())
	s.choose(sized(450, 300, 200), false, now.Add(2*relationRefreshEvery), 2, true)
	assert.Equal(t, []uint32{1, 2}, s.oids())
}

func tableInventory(counters ...int64) *sqlmock.Rows {
	return tableInventoryAt("", counters...)
}

// tableInventoryAt returns the table activity rows of a database whose statistics were last reset at statsReset
// ("" for NULL).
func tableInventoryAt(statsReset string, counters ...int64) *sqlmock.Rows {
	r := sqlmock.NewRows([]string{"datname", "stats_reset", "relid", "schemaname", "relname", "seq_tup_read", "idx_tup_fetch", "n_tup_ins", "n_tup_upd", "n_tup_del"})
	for i, n := range counters {
		r.AddRow("db", statsReset, i+1, "public", fmt.Sprintf("t%d", i+1), n, 0, 0, 0, 0)
	}
	return r
}

func indexInventory() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"datname", "relid", "indexrelid", "schemaname", "relname", "indexrelname", "size"}).AddRow("db", 3, 11, "public", "t3", "i1", 8192)
}

func TestRefreshRelationsPrimaryAndSecondary(t *testing.T) {
	c := New()
	primary, pm := newMock(t)
	secondary, sm := newMock(t)
	c.db = primary
	c.secondaryDBs["secondary"] = &secondaryDB{db: secondary}
	c.MaxDBTables, c.MaxDBIndexes = 1, 1
	now := time.Unix(1000, 0)
	for _, m := range []sqlmock.Sqlmock{pm, sm} {
		m.ExpectQuery(queryRelationActivity(false)).WillReturnRows(tableInventory(10000, 0, 0))
		m.ExpectQuery(queryRelationActivity(true)).WillReturnRows(indexInventory())
	}
	c.refreshRelations(now)
	for _, db := range []*sql.DB{primary, secondary} {
		assert.Empty(t, c.relationsFor(db).tables.selected)
		assert.Equal(t, []uint32{11}, c.relationsFor(db).indexes.oids())
	}
	pm.ExpectQuery(queryRelationActivity(false)).WillReturnRows(tableInventory(10000, 10, 0))
	sm.ExpectQuery(queryRelationActivity(false)).WillReturnRows(tableInventory(10000, 0, 10))
	c.refreshRelations(now.Add(time.Second))
	assert.Equal(t, []uint32{2}, c.relationsFor(primary).tables.oids())
	assert.Equal(t, []uint32{3}, c.relationsFor(secondary).tables.oids())
	// No refresh between the warmup and the next five-minute window.
	c.refreshRelations(now.Add(time.Minute))
	// A failed inventory, including an error after partial rows, cannot replace a baseline.
	pm.ExpectQuery(queryRelationActivity(false)).WillReturnRows(tableInventory(99999, 0).RowError(1, errors.New("interrupted")))
	pm.ExpectQuery(queryRelationActivity(true)).WillReturnError(errors.New("unavailable"))
	sm.ExpectQuery(queryRelationActivity(false)).WillReturnError(errors.New("unavailable"))
	sm.ExpectQuery(queryRelationActivity(true)).WillReturnRows(indexInventory())
	c.refreshRelations(now.Add(6 * time.Minute))
	assert.Equal(t, now.Add(time.Second), c.relationsFor(primary).tables.observed)
	assert.Equal(t, []uint32{2}, c.relationsFor(primary).tables.oids())
	assert.NoError(t, pm.ExpectationsWereMet())
	assert.NoError(t, sm.ExpectationsWereMet())
}

// Before PostgreSQL 15 a database's stats_reset is NULL until the statistics collector first records activity in it,
// and that first timestamp starts the counters rather than resetting them. From PostgreSQL 15 on, stats_reset stays
// NULL until the first pg_stat_reset(), so its first timestamp is a reset.
func TestRefreshRelationsStatsReset(t *testing.T) {
	const first, later = "2026-12-06 16:17:43.545614+00", "2026-12-06 16:20:00.000001+00"
	tests := map[string]struct {
		version       int
		before, after string
		reset         bool
	}{
		"PostgreSQL 12: the first timestamp is not a reset": {version: 120022, before: "", after: first},
		"PostgreSQL 14: the first timestamp is not a reset": {version: 140004, before: "", after: first},
		"PostgreSQL 14: a later reset is a reset":           {version: 140004, before: first, after: later, reset: true},
		"PostgreSQL 14: losing the statistics is a reset":   {version: 140004, before: first, after: "", reset: true},
		"PostgreSQL 15: the first timestamp is a reset":     {version: 150000, before: "", after: first, reset: true},
		"PostgreSQL 17: an unchanged timestamp is no reset": {version: 170002, before: first, after: first},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			db, mock := newMock(t)
			c.db, c.server.version = db, test.version
			c.MaxDBTables, c.MaxDBIndexes = 1, 0
			now := time.Unix(1000, 0)

			// Three tables over a limit of one: the first scan sets the baseline, the second selects t2, the busiest.
			mock.ExpectQuery(queryRelationActivity(false)).WillReturnRows(tableInventoryAt(test.before, 10000, 0, 0))
			c.refreshRelations(now)
			mock.ExpectQuery(queryRelationActivity(false)).WillReturnRows(tableInventoryAt(test.before, 10000, 10, 0))
			c.refreshRelations(now.Add(time.Second))
			require.Equal(t, []uint32{2}, c.relationsFor(db).tables.oids())
			selected := &tableMetrics{owner: db, oid: 2, db: "db", schema: "public", name: "t2", sampled: true, ioSampled: true}
			c.mx.tables[selected.key()] = selected

			// Table t3 gains rows. Measured from a valid baseline it replaces t2; after a reset no table has a rate
			// yet and t2 keeps its place.
			mock.ExpectQuery(queryRelationActivity(false)).WillReturnRows(tableInventoryAt(test.after, 10000, 10, 100000))
			c.refreshRelations(now.Add(time.Second + relationRefreshEvery))
			require.NoError(t, mock.ExpectationsWereMet())

			want := []uint32{3}
			if test.reset {
				want = []uint32{2}
			}
			assert.Equal(t, want, c.relationsFor(db).tables.oids())
			assert.Equal(t, !test.reset, selected.sampled, "a reset invalidates the table derivatives")
			assert.Equal(t, !test.reset, selected.ioSampled, "a reset invalidates the table I/O derivatives")
		})
	}
}

func TestRefreshRelationsRetryAfterFailure(t *testing.T) {
	c := New()
	db, mock := newMock(t)
	c.db = db
	c.MaxDBTables, c.MaxDBIndexes = 1, 0
	now := time.Unix(1000, 0)
	mock.ExpectQuery(queryRelationActivity(false)).WillReturnError(errors.New("timeout"))
	c.refreshRelations(now)
	mock.ExpectQuery(queryRelationActivity(false)).WillReturnRows(tableInventory(1, 2))
	c.refreshRelations(now.Add(time.Second))
	c.refreshRelations(now.Add(relationRetryEvery - time.Second))
	assert.Error(t, mock.ExpectationsWereMet(), "a failed scan is not retried before the retry interval")
	c.refreshRelations(now.Add(relationRetryEvery))
	assert.NoError(t, mock.ExpectationsWereMet())
}

const joinedChartIDLimitation = "V2 chart IDs join by_labels values with \"_\", so these relations share one chart; known limitation, see https://github.com/netdata/netdata/issues/25146"

func TestRelationLimitsAndResetAllocations(t *testing.T) {
	c := New()
	assert.Equal(t, int64(50), c.MaxDBTables)
	assert.Equal(t, int64(250), c.MaxDBIndexes)
	c.MaxDBTables = -1
	require.Error(t, c.validateConfig())
	c.MaxDBTables, c.MaxDBIndexes = 0, -1
	require.Error(t, c.validateConfig())
	c.MaxDBIndexes = 0
	db, mock := newMock(t)
	c.db = db
	c.refreshRelations(time.Now()) // Unlimited collection needs no ranking snapshots.
	assert.NoError(t, mock.ExpectationsWereMet())
	for i := 0; i < 500; i++ {
		c.getTableMetrics(fmt.Sprint(i), "db", "public")
	}
	assert.Zero(t, testing.AllocsPerRun(10, c.resetMetrics))
}

// Reset, derivation and the store write visit selected details only: O(N), with no retained-candidate work.
// Timings are a development-machine trend; allocations and scaling are the envelope.
func BenchmarkRelationMetrics(b *testing.B) {
	for _, n := range []int{50, 500} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			c := New()
			if err := c.Init(context.Background()); err != nil {
				b.Fatal(err)
			}
			managed, _ := metrix.AsCycleManagedStore(c.MetricStore())
			cc := managed.CycleController()
			cycle := func() {
				c.deriveMetrics()
				cc.BeginCycle()
				c.writeMetrics()
				if err := cc.CommitCycleSuccess(); err != nil {
					b.Fatal(err)
				}
			}
			for i := 0; i < n; i++ {
				m := c.getTableMetrics(fmt.Sprint(i), "db", "public")
				m.updated, m.ioUpdated = true, true
			}
			cycle()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				c.resetMetrics()
				for _, m := range c.mx.tables {
					m.updated, m.ioUpdated = true, true
				}
				cycle()
			}
		})
	}
}

// Refresh retains O(M) candidate counters and sorts O(M log M); details stay O(N).
func BenchmarkRelationSelection(b *testing.B) {
	for _, n := range []int{50, 5000, 50000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			rows := make(map[uint32]relationActivity, n)
			for i := 0; i < n; i++ {
				rows[uint32(i)] = activity(uint32(i), fmt.Sprint(i), int64(i))
			}
			s := relationSelection{}
			now := time.Unix(1000, 0)
			s.choose(rows, false, now, 50, false)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				now = now.Add(time.Minute)
				s.choose(rows, false, now, 50, false)
			}
		})
	}
}
