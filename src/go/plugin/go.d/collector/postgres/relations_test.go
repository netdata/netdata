// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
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
		reset         string
		want          uint32
	}{
		"recent activity beats history":       {before: activityRows(activity(1, "historical", 100000), activity(2, "active", 0)), after: activityRows(activity(1, "historical", 100000), activity(2, "active", 1)), want: 2},
		"all five row counters contribute":    {before: activityRows(activity(1, "a", 0), activity(2, "b", 0)), after: activityRows(activity(1, "a", 4), activity(2, "b", 1, 1, 1, 1, 1)), want: 2},
		"reset invalidates whole vector":      {before: activityRows(activity(1, "a", 100, 100), activity(2, "b", 0)), after: activityRows(activity(1, "a", 1000, 99), activity(2, "b", 1)), want: 2},
		"new object has no lifetime activity": {before: activityRows(activity(1, "a", 0)), after: activityRows(activity(1, "a", 1), activity(2, "b", 100000)), want: 1},
		"rename starts new baseline":          {before: activityRows(activity(1, "a", 0), activity(2, "b", 0)), after: activityRows(activity(1, "renamed", 100000), activity(2, "b", 1)), want: 2},
		"database reset starts new baseline":  {before: activityRows(activity(1, "a", 0), activity(2, "b", 0)), after: activityRows(activity(1, "a", 1), activity(2, "b", 100000)), reset: "new", want: 1},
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
			s.choose(test.after, test.reset, now.Add(17*time.Second), 1, false)
			assert.Equal(t, []uint32{test.want}, s.oids())
		})
	}
}

func TestRelationSelectionWarmup(t *testing.T) {
	now := time.Unix(1000, 0)
	rows := activityRows(activity(1, "a", 1000), activity(2, "b", 0))
	var oversized relationSelection
	oversized.choose(rows, "", now, 1, false)
	assert.Empty(t, oversized.selected)
	assert.False(t, oversized.warmed)
	oversized.choose(activityRows(activity(1, "a", 1000), activity(2, "b", 5)), "", now.Add(time.Second), 1, false)
	assert.Equal(t, []uint32{2}, oversized.oids())
	assert.True(t, oversized.warmed)
	var small relationSelection
	small.choose(rows, "", now, 2, false)
	assert.Len(t, small.selected, 2)
	assert.True(t, small.warmed)
	var largeLimit relationSelection
	largeLimit.choose(rows, "", now, 1<<40, false)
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
	s.choose(sized(100, 300, 200), "", now, 2, true)
	assert.Equal(t, []uint32{2, 3}, s.oids())
	assert.True(t, s.warmed)
	assert.Nil(t, s.previous)
	// Index 1 grows past selected index 3 (200) but not past twice its size.
	s.choose(sized(350, 300, 200), "", now.Add(relationRefreshEvery), 2, true)
	assert.Equal(t, []uint32{2, 3}, s.oids())
	s.choose(sized(450, 300, 200), "", now.Add(2*relationRefreshEvery), 2, true)
	assert.Equal(t, []uint32{1, 2}, s.oids())
}

// pgx accepts oid arrays; sqlmock's default database/sql converter does not.
type oidArrayConverter struct{}

func (oidArrayConverter) ConvertValue(v any) (driver.Value, error) {
	if _, ok := v.([]uint32); ok {
		return v, nil
	}
	return driver.DefaultParameterConverter.ConvertValue(v)
}

func newRelationsMock(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual), sqlmock.ValueConverterOption(oidArrayConverter{}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db, mock
}

func tableInventory(counters ...int64) *sqlmock.Rows {
	r := sqlmock.NewRows([]string{"datname", "stats_reset", "relid", "schemaname", "relname", "seq_tup_read", "idx_tup_fetch", "n_tup_ins", "n_tup_upd", "n_tup_del"})
	for i, n := range counters {
		r.AddRow("db", "", i+1, "public", fmt.Sprintf("t%d", i+1), n, 0, 0, 0, 0)
	}
	return r
}

func indexInventory() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"datname", "relid", "indexrelid", "schemaname", "relname", "indexrelname", "size"}).AddRow("db", 3, 11, "public", "t3", "i1", 8192)
}

func TestRefreshRelationsPrimaryAndSecondary(t *testing.T) {
	c := New()
	primary, pm := newRelationsMock(t)
	secondary, sm := newRelationsMock(t)
	c.db = primary
	c.dbConns["secondary"] = &dbConn{db: secondary}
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

func TestRefreshRelationsRetryAfterFailure(t *testing.T) {
	c := New()
	db, mock := newRelationsMock(t)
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

func tableDetails(oid uint32, name string, updates, hot int64) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"datname", "relid", "schemaname", "relname", "parent_relname", "n_tup_upd", "n_tup_hot_upd", "total_relation_size"}).AddRow("db", oid, "public", name, "", updates, hot, 10000)
}

func TestRelationDetailsFailureRotationAndReturn(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newRelationsMock(t)
	c.db = db
	c.MaxDBTables = 1
	s := &c.relationsFor(db).tables
	s.selected = activityRows(activity(1, "t1", 0))
	mock.ExpectQuery(queryStatUserTables(true)).WithArgs(sqlmock.AnyArg()).WillReturnRows(tableDetails(1, "t1", 100, 20))
	require.NoError(t, c.doDBQueryStatUserTables(db))
	hot := tableSeries("table_n_tup_hot_upd_perc", "db", "public", "t1")
	upd := tableSeries("table_n_tup_upd", "db", "public", "t1")
	mx := publishCycle(t, c)
	assert.NotContains(t, mx, hot)
	// Public metric identities are preserved across selection changes.
	require.NotEmpty(t, mx[upd])
	c.resetMetrics()
	mock.ExpectQuery(queryStatUserTables(true)).WithArgs(sqlmock.AnyArg()).WillReturnRows(tableDetails(1, "t1", 120, 40))
	require.NoError(t, c.doDBQueryStatUserTables(db))
	mx = publishCycle(t, c)
	assert.Equal(t, 100.0, mx[hot])
	c.resetMetrics()
	mock.ExpectQuery(queryStatUserTables(true)).WithArgs(sqlmock.AnyArg()).WillReturnError(errors.New("timeout"))
	require.Error(t, c.doDBQueryStatUserTables(db))
	mx = publishCycle(t, c)
	assert.NotContains(t, mx, upd)
	assert.Len(t, c.mx.tables, 1)
	s.selected = activityRows(activity(2, "t2", 0))
	c.retireUnselected(db, false)
	assert.Empty(t, c.mx.tables)
	s.selected = activityRows(activity(1, "t1", 0))
	mock.ExpectQuery(queryStatUserTables(true)).WithArgs(sqlmock.AnyArg()).WillReturnRows(tableDetails(1, "t1", 10000, 9000))
	require.NoError(t, c.doDBQueryStatUserTables(db))
	mx = publishCycle(t, c)
	assert.Equal(t, 10000.0, mx[upd])
	assert.NotContains(t, mx, hot)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestLateBloatSeries(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	m := c.getTableMetrics("t", "db", "public")
	m.updated = true
	m.heapBlksRead.last, m.idxBlksRead.last, m.toastBlksRead.last, m.tidxBlksRead.last = -1, -1, -1, -1
	i := c.getIndexMetrics("i", "t", "db", "public")
	i.updated = true
	tableBloat := tableSeries("table_bloat_size", "db", "public", "t")
	indexBloat := indexSeries("index_bloat_size", "db", "public", "t", "i")
	mx := publishCycle(t, c)
	assert.NotContains(t, mx, tableBloat)
	assert.NotContains(t, mx, indexBloat)
	c.resetMetrics()
	m.updated, i.updated = true, true
	m.bloatSize, m.bloatSizePerc, m.bloatValid = new(int64(12)), new(int64(1)), true
	i.bloatSize, i.bloatSizePerc, i.bloatValid = new(int64(12)), new(int64(1)), true
	mx = publishCycle(t, c)
	assert.Equal(t, 12.0, mx[tableBloat])
	assert.Equal(t, 12.0, mx[indexBloat])
}

func TestRelationDetailsCommitOnlyCompleteQueries(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newRelationsMock(t)
	c.db = db
	c.MaxDBTables, c.MaxDBIndexes = 0, 0
	mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(1, "t1", 100, 20))
	require.NoError(t, c.doDBQueryStatUserTables(db))
	publishCycle(t, c)
	c.resetMetrics()
	mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(1, "t1", 99999, 99999).AddRow("db", 2, "public", "t2", "", 1, 1, 100).RowError(1, errors.New("partial")))
	require.Error(t, c.doDBQueryStatUserTables(db))
	assert.Len(t, c.mx.tables, 1)
	assert.Equal(t, int64(100), c.mx.tables[tableKey{db: "db", schema: "public", name: "t1"}].nTupUpd.last)
	mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(1, "t1", 120, 30))
	require.NoError(t, c.doDBQueryStatUserTables(db))
	mx := publishCycle(t, c)
	assert.NotContains(t, mx, tableSeries("table_n_tup_hot_upd_perc", "db", "public", "t1"))
	// Recreation under the same name cannot inherit derivative or slow-value state.
	c.resetMetrics()
	mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(2, "t1", 200, 100))
	require.NoError(t, c.doDBQueryStatUserTables(db))
	assert.Equal(t, uint32(2), c.mx.tables[tableKey{db: "db", schema: "public", name: "t1"}].oid)
	assert.False(t, c.mx.tables[tableKey{db: "db", schema: "public", name: "t1"}].sampled)
	// A successful empty index query retires indexes; failures keep them, with a gap in their series.
	idxRows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"datname", "indexrelid", "schemaname", "relname", "indexrelname", "idx_scan"}).AddRow("db", 11, "public", "t1", "i1", 10)
	}
	mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(idxRows())
	require.NoError(t, c.doDBQueryStatUserIndexes(db))
	size := indexSeries("index_size", "db", "public", "t1", "i1")
	mx = publishCycle(t, c)
	assert.Contains(t, mx, size)
	c.resetMetrics()
	idx := c.mx.indexes[indexKey{db: "db", schema: "public", table: "t1", name: "i1"}]
	mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnError(errors.New("timeout"))
	require.Error(t, c.doDBQueryStatUserIndexes(db))
	mx = publishCycle(t, c)
	assert.Same(t, idx, c.mx.indexes[indexKey{db: "db", schema: "public", table: "t1", name: "i1"}])
	assert.NotContains(t, mx, size)
	mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "indexrelid", "schemaname", "relname", "indexrelname", "idx_scan"}))
	require.NoError(t, c.doDBQueryStatUserIndexes(db))
	assert.Empty(t, c.mx.indexes)
	assert.NoError(t, mock.ExpectationsWereMet())
}

const joinedChartIDLimitation = "V2 chart IDs join by_labels values with \"_\", so these relations share one chart; known limitation, see https://github.com/netdata/netdata/issues/25146"

func TestIndexIdentityAmbiguousNames(t *testing.T) {
	type index struct {
		oid         uint32
		table, name string
	}
	sizeChart := func(table, index string) string {
		return manifestChart{Context: "postgres.index_size", Labels: map[string]string{
			"database": "db", "schema": "public", "table": table, "parent_table": "", "index": index,
		}}.key()
	}
	tests := map[string]struct {
		indexes    []index
		wantCharts []string
		skip       string
	}{
		"index name extends the table name": {
			indexes:    []index{{11, "order_items", "pk"}, {12, "items", "pk_order"}},
			wantCharts: []string{sizeChart("items", "pk_order"), sizeChart("order_items", "pk")},
		},
		"table name extends into the index name": {
			indexes:    []index{{13, "a", "b_c"}, {14, "a_b", "c"}},
			wantCharts: []string{sizeChart("a", "b_c"), sizeChart("a_b", "c")},
			skip:       joinedChartIDLimitation,
		},
		"whitespace and underscore share one identity": {
			indexes:    []index{{21, "t", "a b"}, {22, "t", "a_b"}},
			wantCharts: []string{sizeChart("t", "a_b")},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if test.skip != "" {
				t.Skip(test.skip)
			}
			c := New()
			require.NoError(t, c.Init(context.Background()))
			db, mock := newRelationsMock(t)
			c.db, c.MaxDBIndexes = db, 0
			r := newChartRenderer()
			for cycle := range 3 {
				rows := sqlmock.NewRows([]string{"datname", "indexrelid", "schemaname", "relname", "indexrelname", "size"})
				// The query has no ORDER BY; alternate the row order between cycles.
				for i := range test.indexes {
					idx := test.indexes[i]
					if cycle%2 == 1 {
						idx = test.indexes[len(test.indexes)-1-i]
					}
					rows.AddRow("db", idx.oid, "public", idx.table, idx.name, 100)
				}
				c.resetMetrics()
				mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(rows)
				require.NoError(t, c.doDBQueryStatUserIndexes(db))
				publishCycle(t, c)
				for _, ch := range r.plan(t, c) {
					if ch.Context == "postgres.index_size" {
						assert.Equal(t, 100.0, valueOrNaN(ch.Dims[0].Value), "cycle %d: chart %s", cycle, ch.key())
					}
				}
				assert.Empty(t, r.removed, "cycle %d", cycle)
				assert.Equal(t, slices.Sorted(slices.Values(test.wantCharts)), r.live("postgres.index_size"), "cycle %d", cycle)
			}
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestTableIdentityAcrossDatabases(t *testing.T) {
	t.Skip(joinedChartIDLimitation)
	c := New()
	require.NoError(t, c.Init(context.Background()))
	primary, pm := newRelationsMock(t)
	secondary, sm := newRelationsMock(t)
	c.db = primary
	c.dbConns["app_x"] = &dbConn{db: secondary}
	c.MaxDBTables = 0
	rows := func(db, schema string, updates, hot int64) *sqlmock.Rows {
		return sqlmock.NewRows([]string{"datname", "relid", "schemaname", "relname", "parent_relname", "n_tup_upd", "n_tup_hot_upd", "total_relation_size"}).
			AddRow(db, 1, schema, "t", "", updates, hot, 1)
	}
	hotChart := func(db, schema string) string {
		return manifestChart{Context: "postgres.table_ops_rows_hot_ratio", Labels: map[string]string{
			"database": db, "schema": schema, "table": "t", "parent_table": "",
		}}.key()
	}
	// "t" in app/x_s and "t" in app_x/s are distinct charts.
	want := []string{hotChart("app", "x_s"), hotChart("app_x", "s")}
	r := newChartRenderer()
	for cycle := range 3 {
		c.resetMetrics()
		n := int64(cycle)
		pm.ExpectQuery(queryStatUserTables(false)).WillReturnRows(rows("app", "x_s", 100+10*n, 5*n))
		pm.ExpectQuery(queryStatIOUserTables(false)).WillReturnRows(sqlmock.NewRows([]string{"datname"}))
		sm.ExpectQuery(queryStatUserTables(false)).WillReturnRows(rows("app_x", "s", 100+10*n, 5*n))
		sm.ExpectQuery(queryStatIOUserTables(false)).WillReturnRows(sqlmock.NewRows([]string{"datname"}))
		require.NoError(t, c.doQueryTablesMetrics())
		publishCycle(t, c)
		charts := r.plan(t, c)
		assert.Empty(t, r.removed, "cycle %d", cycle)
		if cycle == 0 {
			continue
		}
		assert.Equal(t, want, r.live("postgres.table_ops_rows_hot_ratio"), "cycle %d", cycle)
		for _, ch := range charts {
			if ch.Context == "postgres.table_ops_rows_hot_ratio" {
				assert.Equal(t, 50.0, valueOrNaN(ch.Dims[0].Value), "cycle %d: chart %s", cycle, ch.key())
			}
		}
	}
	assert.NoError(t, pm.ExpectationsWereMet())
	assert.NoError(t, sm.ExpectationsWereMet())
}

func TestBloatChartsAcrossSchemas(t *testing.T) {
	type relation struct {
		schema                 string
		tableOID, indexOID     int
		tableBytes, indexBytes int
	}
	render := func(relations ...relation) []manifestChart {
		t.Helper()
		c := New()
		c.MaxDBTables, c.MaxDBIndexes = 0, 0
		require.NoError(t, c.Init(context.Background()))
		t.Cleanup(func() { c.Cleanup(context.Background()) })
		db, mock := newRelationsMock(t)

		tables := sqlmock.NewRows([]string{"relid", "datname", "schemaname", "relname", "total_relation_size"})
		indexes := sqlmock.NewRows([]string{"indexrelid", "datname", "schemaname", "relname", "indexrelname", "size"})
		bloat := sqlmock.NewRows([]string{"db", "schemaname", "tablename", "wastedbytes", "iname", "wastedibytes"})
		for _, r := range relations {
			tables.AddRow(r.tableOID, "perc", r.schema, "orders", r.tableBytes)
			indexes.AddRow(r.indexOID, "perc", r.schema, "orders", "orders_idx", r.indexBytes)
			bloat.AddRow("perc", r.schema, "orders", 120, "orders_idx", 30)
		}
		mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tables)
		mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(indexes)
		mock.ExpectQuery(queryBloat(false)).WillReturnRows(bloat)
		require.NoError(t, c.doDBQueryStatUserTables(db))
		require.NoError(t, c.doDBQueryStatUserIndexes(db))
		require.NoError(t, c.doDBQueryBloat(db))
		require.NoError(t, mock.ExpectationsWereMet())

		publishCycle(t, c)
		charts := slices.DeleteFunc(newChartRenderer().plan(t, c), func(ch manifestChart) bool { return ch.Family != "bloat" })
		require.NotEmpty(t, charts)
		return charts
	}

	// With context-derived IDs, the "perc" in a percentage chart's ID could also come from the database name.
	public := relation{schema: "public", tableOID: 1, indexOID: 11, tableBytes: 1200, indexBytes: 300}
	other := relation{schema: "perc_public", tableOID: 2, indexOID: 12, tableBytes: 2400, indexBytes: 600}
	want := append(render(public), render(other)...)
	assert.ElementsMatch(t, want, render(public, other))
}

func TestSlowRelationMetricsDatabaseOwnership(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	one, mock := newRelationsMock(t)
	two, _ := newRelationsMock(t)
	c.MaxDBTables, c.MaxDBIndexes = 0, 0
	m := c.getTableMetrics("t", "one", "public")
	m.owner = one
	m.updated = true
	m.bloatSize, m.bloatSizePerc = new(int64(20)), new(int64(1))
	m.nullColumns = new(int64(2))
	other := c.getTableMetrics("t", "two", "public")
	*other = *m
	other.owner = two
	other.db = "two"
	mock.ExpectQuery(queryBloat(false)).WillReturnRows(sqlmock.NewRows([]string{"db", "schemaname", "tablename", "wastedbytes", "iname", "wastedibytes"}))
	require.NoError(t, c.doDBQueryBloat(one))
	assert.Equal(t, int64(0), *m.bloatSize)
	assert.Equal(t, int64(20), *other.bloatSize)
	mock.ExpectQuery(queryColumnsStats(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "schemaname", "relname", "null_percent"}))
	require.NoError(t, c.doDBQueryColumns(one))
	assert.Equal(t, int64(0), *m.nullColumns)
	assert.Equal(t, int64(2), *other.nullColumns)
	mock.ExpectQuery(queryBloat(false)).WillReturnError(errors.New("timeout"))
	require.Error(t, c.doDBQueryBloat(one))
	assert.False(t, m.bloatValid)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestIndexBloatMatchesIndexName(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newRelationsMock(t)
	c.db, c.MaxDBTables, c.MaxDBIndexes = db, 0, 0
	// "a b" and "a_b" share one chart identity; the lowest OID ("a b") holds it.
	mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "indexrelid", "schemaname", "relname", "indexrelname", "size"}).
		AddRow("db", 21, "public", "t", "a b", 1000).
		AddRow("db", 22, "public", "t", "a_b", 1000))
	require.NoError(t, c.doDBQueryStatUserIndexes(db))
	mock.ExpectQuery(queryBloat(false)).WillReturnRows(sqlmock.NewRows([]string{"db", "schemaname", "tablename", "wastedbytes", "iname", "wastedibytes"}).
		AddRow("db", "public", "t", 0, "a b", 11).
		AddRow("db", "public", "t", 0, "a_b", 99))
	require.NoError(t, c.doDBQueryBloat(db))
	holder := c.mx.indexes[indexKey{db: "db", schema: "public", table: "t", name: "a_b"}]
	require.NotNil(t, holder)
	assert.Equal(t, uint32(21), holder.oid)
	require.NotNil(t, holder.bloatSize)
	assert.Equal(t, int64(11), *holder.bloatSize)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSlowRelationMetricsDetailGap(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newRelationsMock(t)
	c.db = db
	c.MaxDBTables, c.MaxDBIndexes = 0, 0
	stats := func() {
		mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(1, "t", 100, 20))
		require.NoError(t, c.doDBQueryStatUserTables(db))
		mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "indexrelid", "schemaname", "relname", "indexrelname", "idx_scan", "size"}).AddRow("db", 11, "public", "t", "i", 10, 1000))
		require.NoError(t, c.doDBQueryStatUserIndexes(db))
	}
	slow := func() {
		mock.ExpectQuery(queryBloat(false)).WillReturnRows(sqlmock.NewRows([]string{"db", "schemaname", "tablename", "wastedbytes", "iname", "wastedibytes"}).AddRow("db", "public", "t", 100, "i", 50))
		require.NoError(t, c.doDBQueryBloat(db))
		mock.ExpectQuery(queryColumnsStats(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "schemaname", "relname", "null_percent"}).AddRow("db", "public", "t", 100))
		require.NoError(t, c.doDBQueryColumns(db))
	}
	stats()
	slow()
	publishCycle(t, c)
	c.resetMetrics()
	// A slow observation can succeed while the current detail/size sample is missing.
	mock.ExpectQuery(queryStatUserTables(false)).WillReturnError(errors.New("timeout"))
	require.Error(t, c.doDBQueryStatUserTables(db))
	mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnError(errors.New("timeout"))
	require.Error(t, c.doDBQueryStatUserIndexes(db))
	slow()
	table := c.getTableMetrics("t", "db", "public")
	index := c.getIndexMetrics("i", "t", "db", "public")
	assert.Equal(t, int64(100), *table.bloatSize)
	assert.Equal(t, int64(50), *index.bloatSize)
	assert.False(t, table.bloatValid)
	assert.False(t, index.bloatValid)
	assert.False(t, table.nullValid)
	stats()
	tableBloat := tableSeries("table_bloat_size", "db", "public", "t")
	indexBloat := indexSeries("index_bloat_size", "db", "public", "t", "i")
	nullColumns := tableSeries("table_null_columns", "db", "public", "t")
	mx := publishCycle(t, c)
	assert.NotContains(t, mx, tableBloat)
	assert.NotContains(t, mx, indexBloat)
	assert.NotContains(t, mx, nullColumns)
	// Only the next complete slow refresh restores these samples.
	c.resetMetrics()
	stats()
	slow()
	mx = publishCycle(t, c)
	assert.Equal(t, 100.0, mx[tableBloat])
	assert.Equal(t, 50.0, mx[indexBloat])
	assert.Equal(t, 1.0, mx[nullColumns])
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestRelationLimitsAndResetAllocations(t *testing.T) {
	c := New()
	assert.Equal(t, int64(50), c.MaxDBTables)
	assert.Equal(t, int64(250), c.MaxDBIndexes)
	c.MaxDBTables = -1
	require.Error(t, c.validateConfig())
	c.MaxDBTables, c.MaxDBIndexes = 0, -1
	require.Error(t, c.validateConfig())
	c.MaxDBIndexes = 0
	db, mock := newRelationsMock(t)
	c.db = db
	c.refreshRelations(time.Now()) // Unlimited collection needs no ranking snapshots.
	assert.NoError(t, mock.ExpectationsWereMet())
	for i := 0; i < 500; i++ {
		c.getTableMetrics(fmt.Sprint(i), "db", "public")
	}
	assert.Zero(t, testing.AllocsPerRun(10, c.resetMetrics))
}

func TestRelationIOUnavailablePairSeedsBaseline(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newRelationsMock(t)
	c.db = db
	c.MaxDBTables = 0
	stats := func() {
		mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(1, "t1", 100, 20))
		require.NoError(t, c.doDBQueryStatUserTables(db))
	}
	io := func(read, hit any) {
		mock.ExpectQuery(queryStatIOUserTables(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "relid", "schemaname", "relname", "heap_blks_read_bytes", "heap_blks_hit_bytes", "idx_blks_read_bytes", "idx_blks_hit_bytes"}).AddRow("db", 1, "public", "t1", 0, 10, read, hit))
		require.NoError(t, c.doDBQueryStatIOUserTables(db, true))
	}
	stats()
	io(nil, nil)
	publishCycle(t, c)
	c.resetMetrics()
	stats()
	io(100, 200)
	read := tableSeries("table_idx_blks_read", "db", "public", "t1")
	miss := tableSeries("table_idx_blks_read_perc", "db", "public", "t1")
	mx := publishCycle(t, c)
	assert.Contains(t, mx, read)
	assert.NotContains(t, mx, miss)
	c.resetMetrics()
	stats()
	io(110, 240)
	mx = publishCycle(t, c)
	assert.Equal(t, 20.0, mx[miss])
	assert.NoError(t, mock.ExpectationsWereMet())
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
			s.choose(rows, "", now, 50, false)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				now = now.Add(time.Minute)
				s.choose(rows, "", now, 50, false)
			}
		})
	}
}
