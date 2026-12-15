// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func TestBloatChartsAcrossSchemas(t *testing.T) {
	type relation struct {
		schema                 string
		tableOID, indexOID     int
		tableBytes, indexBytes int
	}
	render := func(relations ...relation) []renderedChart {
		t.Helper()
		c := New()
		c.MaxDBTables, c.MaxDBIndexes = 0, 0
		require.NoError(t, c.Init(context.Background()))
		t.Cleanup(func() { c.Cleanup(context.Background()) })
		db, mock := newMock(t)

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
		require.NoError(t, c.collectTableStatsIn(db))
		require.NoError(t, c.collectIndexStatsIn(db))
		require.NoError(t, c.collectBloatIn(db))
		require.NoError(t, mock.ExpectationsWereMet())

		publishCycle(t, c)
		charts := slices.DeleteFunc(newChartRenderer().plan(t, c), func(ch renderedChart) bool { return ch.Family != "bloat" })
		require.NotEmpty(t, charts)
		return charts
	}

	// With context-derived IDs, the "perc" in a percentage chart's ID could also come from the database name.
	public := relation{schema: "public", tableOID: 1, indexOID: 11, tableBytes: 1200, indexBytes: 300}
	other := relation{schema: "perc_public", tableOID: 2, indexOID: 12, tableBytes: 2400, indexBytes: 600}
	want := append(render(public), render(other)...)
	assert.ElementsMatch(t, want, render(public, other))
}

// The bloat alerts compare the relation size, read from a variable of the bloat ratio chart, with a size in bytes. A
// relation without a bloat estimate has no bloat ratio chart.
func TestBloatAlertSizeVariables(t *testing.T) {
	c := New()
	c.MaxDBTables, c.MaxDBIndexes = 0, 0
	require.NoError(t, c.Init(context.Background()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	db, mock := newMock(t)

	const tableBytes, indexBytes = 200 << 20, 20 << 20
	mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(
		sqlmock.NewRows([]string{"relid", "datname", "schemaname", "relname", "total_relation_size"}).
			AddRow(1, "db", "public", "orders", tableBytes).
			AddRow(2, "db", "public", "audit", tableBytes))
	mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(
		sqlmock.NewRows([]string{"indexrelid", "datname", "schemaname", "relname", "indexrelname", "size"}).
			AddRow(11, "db", "public", "orders", "orders_pkey", indexBytes).
			AddRow(12, "db", "public", "audit", "audit_pkey", indexBytes))
	mock.ExpectQuery(queryBloat(false)).WillReturnRows(
		sqlmock.NewRows([]string{"db", "schemaname", "tablename", "wastedbytes", "iname", "wastedibytes"}).
			AddRow("db", "public", "orders", 50<<20, "orders_pkey", 5<<20))
	require.NoError(t, c.collectTableStatsIn(db))
	require.NoError(t, c.collectIndexStatsIn(db))
	require.NoError(t, c.collectBloatIn(db))
	require.NoError(t, mock.ExpectationsWereMet())
	publishCycle(t, c)

	// The variables the bloat alerts in health.d/postgres.conf read.
	type sizeVariable struct{ name, table, index string }
	got := make(map[sizeVariable]float64)
	for _, ch := range newChartRenderer().plan(t, c) {
		for _, v := range ch.Vars {
			if v.Name == "table_size" || v.Name == "index_size" {
				require.NotNil(t, v.Value, "%s %s", ch.key(), v.Name)
				got[sizeVariable{v.Name, ch.Labels["table"], ch.Labels["index"]}] = *v.Value
			}
		}
	}
	assert.Equal(t, map[sizeVariable]float64{
		{"table_size", "orders", ""}:            tableBytes,
		{"index_size", "orders", "orders_pkey"}: indexBytes,
	}, got)
}

func TestSlowRelationMetricsDatabaseOwnership(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	one, mock := newMock(t)
	two, _ := newMock(t)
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
	require.NoError(t, c.collectBloatIn(one))
	assert.Equal(t, int64(0), *m.bloatSize)
	assert.Equal(t, int64(20), *other.bloatSize)
	mock.ExpectQuery(queryColumnNullStats(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "schemaname", "relname", "null_percent"}))
	require.NoError(t, c.collectNullColumnsIn(one))
	assert.Equal(t, int64(0), *m.nullColumns)
	assert.Equal(t, int64(2), *other.nullColumns)
	mock.ExpectQuery(queryBloat(false)).WillReturnError(errors.New("timeout"))
	require.Error(t, c.collectBloatIn(one))
	assert.False(t, m.bloatValid)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestIndexBloatMatchesIndexName(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newMock(t)
	c.db, c.MaxDBTables, c.MaxDBIndexes = db, 0, 0
	// "a b" and "a_b" share one chart identity; the lowest OID ("a b") holds it.
	mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "indexrelid", "schemaname", "relname", "indexrelname", "size"}).
		AddRow("db", 21, "public", "t", "a b", 1000).
		AddRow("db", 22, "public", "t", "a_b", 1000))
	require.NoError(t, c.collectIndexStatsIn(db))
	mock.ExpectQuery(queryBloat(false)).WillReturnRows(sqlmock.NewRows([]string{"db", "schemaname", "tablename", "wastedbytes", "iname", "wastedibytes"}).
		AddRow("db", "public", "t", 0, "a b", 11).
		AddRow("db", "public", "t", 0, "a_b", 99))
	require.NoError(t, c.collectBloatIn(db))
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
	db, mock := newMock(t)
	c.db = db
	c.MaxDBTables, c.MaxDBIndexes = 0, 0
	stats := func() {
		mock.ExpectQuery(queryStatUserTables(false)).WillReturnRows(tableDetails(1, "t", 100, 20))
		require.NoError(t, c.collectTableStatsIn(db))
		mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "indexrelid", "schemaname", "relname", "indexrelname", "idx_scan", "size"}).AddRow("db", 11, "public", "t", "i", 10, 1000))
		require.NoError(t, c.collectIndexStatsIn(db))
	}
	slow := func() {
		mock.ExpectQuery(queryBloat(false)).WillReturnRows(sqlmock.NewRows([]string{"db", "schemaname", "tablename", "wastedbytes", "iname", "wastedibytes"}).AddRow("db", "public", "t", 100, "i", 50))
		require.NoError(t, c.collectBloatIn(db))
		mock.ExpectQuery(queryColumnNullStats(false)).WillReturnRows(sqlmock.NewRows([]string{"datname", "schemaname", "relname", "null_percent"}).AddRow("db", "public", "t", 100))
		require.NoError(t, c.collectNullColumnsIn(db))
	}
	stats()
	slow()
	publishCycle(t, c)
	c.resetMetrics()
	// A slow observation can succeed while the current detail/size sample is missing.
	mock.ExpectQuery(queryStatUserTables(false)).WillReturnError(errors.New("timeout"))
	require.Error(t, c.collectTableStatsIn(db))
	mock.ExpectQuery(queryStatUserIndexes(false)).WillReturnError(errors.New("timeout"))
	require.Error(t, c.collectIndexStatsIn(db))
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
