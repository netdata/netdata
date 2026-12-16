// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartemit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func newMockCollector(t *testing.T) (*Collector, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	c := New()
	c.Driver = "pgx"
	c.DSN = "mock"
	c.db = db
	t.Cleanup(func() {
		assert.NoError(t, mock.ExpectationsWereMet())
		c.Cleanup(t.Context())
	})
	return c, mock
}

// Regenerate with go test ./plugin/go.d/collector/sql -run TestCollector_ChartSnapshot -update-chart-snapshot
var updateChartSnapshot = flag.Bool("update-chart-snapshot", false, "rewrite the SQL chart protocol fixture")

func TestCollector_ChartSnapshot(t *testing.T) {
	c, mock := newMockCollector(t)
	c.StaticLabels = map[string]string{"region": "east", "database": "default"}
	c.Queries = []ConfigQueryDef{{ID: "shared", Query: "SELECT traffic"}}
	totals := []ConfigDimConfig{{Name: "reads", Source: "reads"}, {Name: "writes", Source: "writes"}}
	c.Metrics = []ConfigMetricBlock{
		{
			ID: "load", QueryRef: "shared", LabelsFromRow: []ConfigLabelFromRow{{Name: "database", Source: "db"}},
			Charts: []ConfigChartConfig{
				{
					Context:   "db.requests",
					Title:     "Traffic",
					Family:    "SQL",
					Units:     "events/s",
					Type:      "stacked",
					Algorithm: "incremental",
					Dims:      totals,
				},
				{Context: "db.state", Title: "State", Family: "SQL", Units: "status", Dims: []ConfigDimConfig{
					{Name: "active", Source: "state", StatusWhen: &ConfigStatusWhen{
						In: []string{"active", "running"},
					}},
					{Name: "idle", Source: "state", StatusWhen: &ConfigStatusWhen{
						Match: "^idle",
					}},
					{Name: "unknown", Source: "missing"},
				}},
			},
		},
		{
			ID: "load_total", QueryRef: "shared",
			Charts: []ConfigChartConfig{
				{
					Context:   "db.requests",
					Title:     "Traffic mix",
					Family:    "Totals",
					Units:     "percent",
					Algorithm: "percentage-of-absolute-row",
					Dims:      totals,
				},
				{
					Context:   "db.changes",
					Title:     "Change mix",
					Family:    "Totals",
					Units:     "percent",
					Algorithm: "percentage-of-incremental-row",
					Dims:      totals,
				},
			},
		},
		{
			ID: "states", Query: "SELECT counts", Mode: "kv", KVMode: &ConfigKVMode{
				NameCol:  "name",
				ValueCol: "value",
			},
			Charts: []ConfigChartConfig{
				{
					Context: "states",
					Title:   "States",
					Family:  "SQL",
					Units:   "sessions",
					Type:    "area",
					Dims: []ConfigDimConfig{
						{Name: "open", Source: "open"}, {Name: "closed", Source: "closed"},
					},
				},
			},
		},
	}
	require.NoError(t, c.Init(t.Context()))
	mock.ExpectQuery("SELECT traffic").WillReturnRows(sqlmock.NewRows([]string{"db", "reads", "writes", "state"}).
		AddRow("Sales DB", 2.9, 1, "running").AddRow("sales.db", 3.9, nil, "idle in transaction")).RowsWillBeClosed()
	mock.ExpectQuery("SELECT counts").WillReturnRows(sqlmock.NewRows([]string{"name", "value"}).
		AddRow("open", 5).AddRow("open", 2).AddRow("closed", "off")).RowsWillBeClosed()
	_, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	engine, err := chartengine.New()
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, chartemit.ApplyPlan(netdataapi.New(&buf), chartPlan(t, c, engine), chartemit.EmitEnv{
		TypeID:      "sql_probe",
		UpdateEvery: 1,
		Plugin:      "go.d",
		Module:      "sql",
		JobName:     "probe",
		CollectedAt: netdataapi.NewSampleTime(time.Unix(1700000000, 0)),
	}))
	// Wall-clock query durations vary. Keep every other protocol field.
	snapshot := regexp.MustCompile("SET 'duration' = [0-9]+").ReplaceAllString(buf.String(), "SET 'duration' = <ms>")
	snapshot = strings.TrimSpace(strings.ReplaceAll(snapshot, " = \n", " = <gap>\n")) + "\n"
	const file = "testdata/chart-snapshot.txt"
	if *updateChartSnapshot {
		require.NoError(t, os.WriteFile(file, []byte(snapshot), 0644))
	}
	want, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, string(want), snapshot)
}

func TestCollector_ChartLifecycle(t *testing.T) {
	c, mock := newMockCollector(t)
	c.Queries = []ConfigQueryDef{{ID: "data", Query: "SELECT counters"}}
	c.Metrics = []ConfigMetricBlock{
		{ID: "rates", QueryRef: "data", LabelsFromRow: []ConfigLabelFromRow{{Source: "db", Name: "database"}},
			Charts: []ConfigChartConfig{{Title: "Counts", Family: "SQL", Units: "events", Context: "counts",
				Dims: []ConfigDimConfig{{Name: "count", Source: "count"}}}}},
		{ID: "version", Query: "SELECT version", Charts: []ConfigChartConfig{{
			Title: "Version", Family: "SQL", Units: "version", Context: "version", Dims: []ConfigDimConfig{{Name: "version", Source: "version"}},
		}}},
	}
	require.NoError(t, c.Init(t.Context()))
	rows := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"db", "count"}) }
	expect := func(data *sqlmock.Rows) {
		mock.ExpectQuery("SELECT counters").WillReturnRows(data).RowsWillBeClosed()
		mock.ExpectQuery("SELECT version").WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(1))
	}
	expect(rows().AddRow("one", 9))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
	mock.ExpectQuery("SELECT counters").WillReturnRows(rows().AddRow("one", 99).AddRow("failed", 7))
	mock.ExpectQuery("SELECT version").WillReturnError(errors.New("late failure"))
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "late failure")
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	engine, err := chartengine.New()
	require.NoError(t, err)
	var chartID string
	poll := func(data *sqlmock.Rows, first bool) []chartengine.UpdateDimensionValue {
		t.Helper()
		expect(data)
		_, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
		require.NoError(t, err)
		var values []chartengine.UpdateDimensionValue
		for _, action := range chartPlan(t, c, engine).Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				require.True(t, first, "unexpected recreation %s", a.ChartID)
				if a.Meta.Context == "sql.pgx_counts" {
					require.Equal(t, "one", a.Labels["database"])
					chartID = a.ChartID
				}
			case chartengine.UpdateChartAction:
				if a.ChartID == chartID {
					values = a.Values
				}
			case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
				t.Fatalf("unexpected expiry %v", a)
			}
		}
		require.NotEmpty(t, chartID)
		return values
	}
	// Check discovered this instance. Its old values and the aborted poll must not surface.
	assert.Equal(t, []chartengine.UpdateDimensionValue{{Name: "count", IsEmpty: true}}, poll(rows(), true))
	assert.Equal(
		t,
		[]chartengine.UpdateDimensionValue{{Name: "count", Int64: 4, Float64: 4}},
		poll(rows().AddRow("one", 4), false),
	)
	// A scan failure after one row must not leak its partial sum into the retry.
	broken := rows().AddRow("one", 10).AddRow("one", 20).RowError(1, errors.New("scan interrupted"))
	mock.ExpectQuery("SELECT counters").WillReturnRows(broken).RowsWillBeClosed()
	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "scan interrupted")
	assert.Equal(
		t,
		[]chartengine.UpdateDimensionValue{{Name: "count", Int64: 3, Float64: 3}},
		poll(rows().AddRow("ONE", 3), false),
	)
	for range 24 {
		require.Equal(t, []chartengine.UpdateDimensionValue{{Name: "count", IsEmpty: true}}, poll(rows(), false))
	}
	assert.Equal(
		t,
		[]chartengine.UpdateDimensionValue{{Name: "count", Int64: 2, Float64: 2}},
		poll(rows().AddRow("ONE", 2), false),
	)
}

func TestCollector_UserMeasureFieldLabel(t *testing.T) {
	c, mock := newMockCollector(t)
	c.Metrics = []ConfigMetricBlock{{
		ID: "sample", Query: "SELECT data", LabelsFromRow: []ConfigLabelFromRow{{Source: "field", Name: "measure_field"}},
		Charts: []ConfigChartConfig{
			{
				Title:   "Fields",
				Family:  "SQL",
				Context: "fields",
				Units:   "events",
				Dims:    []ConfigDimConfig{{Name: "count", Source: "amount"}},
			},
		},
	}}
	require.NoError(t, c.Init(t.Context()))
	mock.ExpectQuery("SELECT data").WillReturnRows(sqlmock.NewRows([]string{"field", "amount"}).AddRow("rows", 42))
	_, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	engine, err := chartengine.New()
	require.NoError(t, err)
	var labels map[string]string
	for _, action := range chartPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Meta.Context == "sql.pgx_fields" {
			labels = a.Labels
		}
	}
	assert.Equal(t, map[string]string{"driver": "pgx", "measure_field": "rows"}, labels)
}
