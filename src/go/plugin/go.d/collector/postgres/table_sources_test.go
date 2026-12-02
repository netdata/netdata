// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"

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
			db, mock := newRelationsMock(t)
			c.db, c.MaxDBTables = db, limit
			c.relationsFor(db).tables.selected = activityRows(activity(1, "t1", 0))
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
				require.NoError(t, c.doQueryTablesMetrics())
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
	db, mock := newRelationsMock(t)
	c.db, c.MaxDBTables = db, 0
	collect := func(stats *sqlmock.Rows, oid uint32, name string) map[string]float64 {
		c.resetMetrics()
		s := mock.ExpectQuery(queryStatUserTables(false))
		if stats == nil {
			s.WillReturnError(errors.New("statistics timeout"))
		} else {
			s.WillReturnRows(stats)
		}
		mock.ExpectQuery(queryStatIOUserTables(false)).WillReturnRows(tableIO(oid, name, 100, 200))
		require.NoError(t, c.doQueryTablesMetrics())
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
	primary, pm := newRelationsMock(t)
	secondary, sm := newRelationsMock(t)
	c.db, c.MaxDBTables = primary, 0
	c.dbConns["secondary"] = &dbConn{db: secondary}
	pm.ExpectQuery(queryStatUserTables(false)).WillReturnError(errors.New("primary stats timeout"))
	pm.ExpectQuery(queryStatIOUserTables(false)).WillReturnRows(tableIO(1, "t1", 100, 200))
	sm.ExpectQuery(queryStatUserTables(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "relid", "schemaname", "relname", "n_tup_upd"}).AddRow("secondary", 1, "public", "t1", 50))
	sm.ExpectQuery(queryStatIOUserTables(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "relid", "schemaname", "relname", "heap_blks_read_bytes", "heap_blks_hit_bytes"}).AddRow("secondary", 1, "public", "t1", 300, 400))
	require.NoError(t, c.doQueryTablesMetrics())
	mx := publishCycle(t, c)
	assert.Equal(t, 100.0, mx[tableSeries("table_heap_blks_read", "db", "public", "t1")])
	assert.NotContains(t, mx, tableSeries("table_n_tup_upd", "db", "public", "t1"))
	assert.Equal(t, 50.0, mx[tableSeries("table_n_tup_upd", "secondary", "public", "t1")])
	assert.Equal(t, 300.0, mx[tableSeries("table_heap_blks_read", "secondary", "public", "t1")])
	assert.NoError(t, pm.ExpectationsWereMet())
	assert.NoError(t, sm.ExpectationsWereMet())
}
