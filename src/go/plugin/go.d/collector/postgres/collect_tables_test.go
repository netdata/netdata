// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tableIO(oid uint32, name string, read, hit int64) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"datname", "relid", "schemaname", "relname", "heap_blks_read_bytes", "heap_blks_hit_bytes"}).AddRow("db", oid, "public", name, read, hit)
}

func TestTableSourcesIndependent(t *testing.T) {
	for _, limit := range []int64{0, 1} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			c := New()
			require.NoError(t, c.Init(context.Background()))
			db, mock := newMock(t)
			c.db, c.MaxDBTables = db, limit
			c.relationsFor(db).tables.selected = activityRows(activity(1, "t1", 0))
			now := time.Unix(1_800_000_000, 0)
			collect := func(stats, io *sqlmock.Rows) map[string]float64 {
				c.resetMetrics()
				s := mock.ExpectQuery(queryStatUserTables(limit > 0))
				i := mock.ExpectQuery(queryStatIOUserTables(limit > 0))
				if limit > 0 {
					s.WithArgs(sqlmock.AnyArg())
					i.WithArgs(sqlmock.AnyArg())
				}
				if stats == nil {
					s.WillReturnError(errors.New("statistics timeout"))
				} else {
					s.WillReturnRows(stats)
				}
				if io == nil {
					i.WillReturnError(errors.New("I/O timeout"))
				} else {
					i.WillReturnRows(io)
				}
				// One update interval later, a query that failed in the last cycle is due again.
				now = now.Add(c.updateInterval())
				c.collectTables(now)
				return publishCycle(t, c)
			}
			s := func(metric string) string { return tableSeries(metric, "db", "public", "t1") }
			mx := collect(tableDetails(1, "t1", 100, 20), tableIO(1, "t1", 100, 200))
			assert.Equal(t, 100.0, mx[s("table_heap_blks_read")])
			m := c.mx.tables[tableKey{db: "db", schema: "public", name: "t1"}]
			mx = collect(nil, tableIO(1, "t1", 110, 240))
			assert.Equal(t, 110.0, mx[s("table_heap_blks_read")])
			assert.Equal(t, 20.0, mx[s("table_heap_blks_read_perc")])
			assert.NotContains(t, mx, s("table_n_tup_upd"))
			assert.NotContains(t, mx, s("table_total_size"))
			// A failed statistics query keeps the table and its instruments.
			assert.Same(t, m.inst, c.mx.tables[tableKey{db: "db", schema: "public", name: "t1"}].inst)
			mx = collect(tableDetails(1, "t1", 120, 30), tableIO(1, "t1", 120, 280))
			assert.Equal(t, 20.0, mx[s("table_heap_blks_read_perc")])
			assert.NotContains(t, mx, s("table_n_tup_hot_upd_perc"))
			partial := tableIO(1, "t1", 9999, 9999).AddRow("db", 2, "public", "t2", 1, 1).RowError(1, errors.New("partial I/O"))
			mx = collect(tableDetails(1, "t1", 130, 35), partial)
			assert.Equal(t, 130.0, mx[s("table_n_tup_upd")])
			assert.NotContains(t, mx, s("table_heap_blks_read"))
			assert.Equal(t, int64(120), c.mx.tables[tableKey{db: "db", schema: "public", name: "t1"}].heapBlksRead.last)
			mx = collect(nil, tableIO(1, "t1", 140, 360))
			assert.Equal(t, 140.0, mx[s("table_heap_blks_read")])
			assert.NotContains(t, mx, s("table_heap_blks_read_perc"))
			mx = collect(nil, tableIO(1, "t1", 150, 400))
			assert.Equal(t, 20.0, mx[s("table_heap_blks_read_perc")])
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestTableIOInitialObservationAndIdentity(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newMock(t)
	c.db, c.MaxDBTables = db, 0
	now := time.Unix(1_800_000_000, 0)
	collect := func(stats *sqlmock.Rows, oid uint32, name string) map[string]float64 {
		c.resetMetrics()
		s := mock.ExpectQuery(queryStatUserTables(false))
		if stats == nil {
			s.WillReturnError(errors.New("statistics timeout"))
		} else {
			s.WillReturnRows(stats)
		}
		mock.ExpectQuery(queryStatIOUserTables(false)).WillReturnRows(tableIO(oid, name, 100, 200))
		now = now.Add(c.updateInterval())
		c.collectTables(now)
		return publishCycle(t, c)
	}
	t1 := func(metric string) string { return tableSeries(metric, "db", "public", "t1") }
	renamed := func(metric string) string { return tableSeries(metric, "db", "public", "renamed") }
	mx := collect(nil, 1, "t1")
	assert.Equal(t, 100.0, mx[t1("table_heap_blks_read")])
	assert.NotContains(t, mx, t1("table_n_tup_upd"))
	assert.NotContains(t, mx, t1("table_idx_blks_read")) // No default zeros for unknown pairs.
	mx = collect(tableDetails(1, "t1", 100, 20), 1, "t1")
	assert.Equal(t, 100.0, mx[t1("table_n_tup_upd")])
	// A relation recreated between the successful stats and I/O queries must not replace that sample.
	mx = collect(tableDetails(1, "t1", 110, 25), 2, "t1")
	assert.Equal(t, 110.0, mx[t1("table_n_tup_upd")])
	assert.NotContains(t, mx, t1("table_heap_blks_read"))
	assert.Equal(t, uint32(1), c.mx.tables[tableKey{db: "db", schema: "public", name: "t1"}].oid)
	// The same applies to rename between the queries, even though the OID stays the same.
	mx = collect(tableDetails(1, "t1", 120, 30), 1, "renamed")
	assert.NotContains(t, mx, renamed("table_heap_blks_read"))
	assert.Len(t, c.mx.tables, 1)
	// A complete independent I/O observation can establish the new identity after stats fails.
	mx = collect(nil, 1, "renamed")
	assert.Equal(t, 100.0, mx[renamed("table_heap_blks_read")])
	assert.NotContains(t, mx, t1("table_heap_blks_read"))
	assert.NotContains(t, c.mx.tables, tableKey{db: "db", schema: "public", name: "t1"})
	old := c.mx.tables[tableKey{db: "db", schema: "public", name: "renamed"}]
	mx = collect(nil, 2, "renamed")
	assert.Equal(t, 100.0, mx[renamed("table_heap_blks_read")])
	assert.NotContains(t, mx, renamed("table_heap_blks_read_perc"))
	assert.Equal(t, uint32(2), c.mx.tables[tableKey{db: "db", schema: "public", name: "renamed"}].oid)
	assert.NotSame(t, old, c.mx.tables[tableKey{db: "db", schema: "public", name: "renamed"}])
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTableSourcesDatabaseIsolation(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	primary, pm := newMock(t)
	secondary, sm := newMock(t)
	c.db, c.MaxDBTables = primary, 0
	c.secondaryDBs["secondary"] = &secondaryDB{db: secondary}
	pm.ExpectQuery(queryStatUserTables(false)).WillReturnError(errors.New("primary stats timeout"))
	pm.ExpectQuery(queryStatIOUserTables(false)).WillReturnRows(tableIO(1, "t1", 100, 200))
	sm.ExpectQuery(queryStatUserTables(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "relid", "schemaname", "relname", "n_tup_upd"}).AddRow("secondary", 1, "public", "t1", 50))
	sm.ExpectQuery(queryStatIOUserTables(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "relid", "schemaname", "relname", "heap_blks_read_bytes", "heap_blks_hit_bytes"}).AddRow("secondary", 1, "public", "t1", 300, 400))
	c.collectTables(c.now())
	mx := publishCycle(t, c)
	assert.Equal(t, 100.0, mx[tableSeries("table_heap_blks_read", "db", "public", "t1")])
	assert.NotContains(t, mx, tableSeries("table_n_tup_upd", "db", "public", "t1"))
	assert.Equal(t, 50.0, mx[tableSeries("table_n_tup_upd", "secondary", "public", "t1")])
	assert.Equal(t, 300.0, mx[tableSeries("table_heap_blks_read", "secondary", "public", "t1")])
	assert.NoError(t, pm.ExpectationsWereMet())
	assert.NoError(t, sm.ExpectationsWereMet())
}

func tableDetails(oid uint32, name string, updates, hot int64) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"datname", "relid", "schemaname", "relname", "parent_relname", "n_tup_upd", "n_tup_hot_upd", "total_relation_size"}).AddRow("db", oid, "public", name, "", updates, hot, 10000)
}

func TestRelationDetailsFailureRotationAndReturn(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newMock(t)
	c.db = db
	c.MaxDBTables = 1
	s := &c.relationsFor(db).tables
	s.selected = activityRows(activity(1, "t1", 0))
	mock.ExpectQuery(queryStatUserTables(true)).WithArgs(sqlmock.AnyArg()).WillReturnRows(tableDetails(1, "t1", 100, 20))
	require.NoError(t, c.collectTableStatsIn(db))
	hot := tableSeries("table_n_tup_hot_upd_perc", "db", "public", "t1")
	upd := tableSeries("table_n_tup_upd", "db", "public", "t1")
	mx := publishCycle(t, c)
	assert.NotContains(t, mx, hot)
	// Public metric identities are preserved across selection changes.
	require.NotEmpty(t, mx[upd])
	c.resetMetrics()
	mock.ExpectQuery(queryStatUserTables(true)).WithArgs(sqlmock.AnyArg()).WillReturnRows(tableDetails(1, "t1", 120, 40))
	require.NoError(t, c.collectTableStatsIn(db))
	mx = publishCycle(t, c)
	assert.Equal(t, 100.0, mx[hot])
	c.resetMetrics()
	mock.ExpectQuery(queryStatUserTables(true)).WithArgs(sqlmock.AnyArg()).WillReturnError(errors.New("timeout"))
	require.Error(t, c.collectTableStatsIn(db))
	mx = publishCycle(t, c)
	assert.NotContains(t, mx, upd)
	assert.Len(t, c.mx.tables, 1)
	s.selected = activityRows(activity(2, "t2", 0))
	c.retireUnselected(db, false)
	assert.Empty(t, c.mx.tables)
	s.selected = activityRows(activity(1, "t1", 0))
	mock.ExpectQuery(queryStatUserTables(true)).WithArgs(sqlmock.AnyArg()).WillReturnRows(tableDetails(1, "t1", 10000, 9000))
	require.NoError(t, c.collectTableStatsIn(db))
	mx = publishCycle(t, c)
	assert.Equal(t, 10000.0, mx[upd])
	assert.NotContains(t, mx, hot)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestRelationDetailsCommitOnlyCompleteQueries(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newMock(t)
	c.db = db
	c.MaxDBTables, c.MaxDBIndexes = 0, 0
	mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(1, "t1", 100, 20))
	require.NoError(t, c.collectTableStatsIn(db))
	publishCycle(t, c)
	c.resetMetrics()
	mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(1, "t1", 99999, 99999).AddRow("db", 2, "public", "t2", "", 1, 1, 100).RowError(1, errors.New("partial")))
	require.Error(t, c.collectTableStatsIn(db))
	assert.Len(t, c.mx.tables, 1)
	assert.Equal(t, int64(100), c.mx.tables[tableKey{db: "db", schema: "public", name: "t1"}].nTupUpd.last)
	mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(1, "t1", 120, 30))
	require.NoError(t, c.collectTableStatsIn(db))
	mx := publishCycle(t, c)
	assert.NotContains(t, mx, tableSeries("table_n_tup_hot_upd_perc", "db", "public", "t1"))
	// Recreation under the same name cannot inherit derivative or slow-value state.
	c.resetMetrics()
	mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(2, "t1", 200, 100))
	require.NoError(t, c.collectTableStatsIn(db))
	assert.Equal(t, uint32(2), c.mx.tables[tableKey{db: "db", schema: "public", name: "t1"}].oid)
	assert.False(t, c.mx.tables[tableKey{db: "db", schema: "public", name: "t1"}].sampled)
	// A successful empty index query retires indexes; failures keep them, with a gap in their series.
	idxRows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"datname", "indexrelid", "schemaname", "relname", "indexrelname", "idx_scan"}).AddRow("db", 11, "public", "t1", "i1", 10)
	}
	mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(idxRows())
	require.NoError(t, c.collectIndexStatsIn(db))
	size := indexSeries("index_size", "db", "public", "t1", "i1")
	mx = publishCycle(t, c)
	assert.Contains(t, mx, size)
	c.resetMetrics()
	idx := c.mx.indexes[indexKey{db: "db", schema: "public", table: "t1", name: "i1"}]
	mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnError(errors.New("timeout"))
	require.Error(t, c.collectIndexStatsIn(db))
	mx = publishCycle(t, c)
	assert.Same(t, idx, c.mx.indexes[indexKey{db: "db", schema: "public", table: "t1", name: "i1"}])
	assert.NotContains(t, mx, size)
	mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "indexrelid", "schemaname", "relname", "indexrelname", "idx_scan"}))
	require.NoError(t, c.collectIndexStatsIn(db))
	assert.Empty(t, c.mx.indexes)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTableIdentityAcrossDatabases(t *testing.T) {
	t.Skip(joinedChartIDLimitation)
	c := New()
	require.NoError(t, c.Init(context.Background()))
	primary, pm := newMock(t)
	secondary, sm := newMock(t)
	c.db = primary
	c.secondaryDBs["app_x"] = &secondaryDB{db: secondary}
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
		c.collectTables(c.now())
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

func TestRelationIOUnavailablePairSeedsBaseline(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newMock(t)
	c.db = db
	c.MaxDBTables = 0
	stats := func() {
		mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(1, "t1", 100, 20))
		require.NoError(t, c.collectTableStatsIn(db))
	}
	io := func(read, hit any) {
		mock.ExpectQuery(queryStatIOUserTables(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "relid", "schemaname", "relname", "heap_blks_read_bytes", "heap_blks_hit_bytes", "idx_blks_read_bytes", "idx_blks_hit_bytes"}).AddRow("db", 1, "public", "t1", 0, 10, read, hit))
		require.NoError(t, c.collectTableIOIn(db, true))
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
