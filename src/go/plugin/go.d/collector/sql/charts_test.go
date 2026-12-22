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

// Regenerate with go test ./plugin/go.d/collector/sql -run TestCollector_ChartSnapshot -update-chart-snapshot
var updateChartSnapshot = flag.Bool("update-chart-snapshot", false, "rewrite the SQL chart protocol fixture")

func TestCollector_ChartSnapshot(t *testing.T) {
	c, mock := newMockCollector(t)
	c.StaticLabels = map[string]string{"region": "east", "database": "default"}
	c.Queries = []QueryConfig{{ID: "shared", Query: "SELECT traffic"}}
	totals := []DimensionConfig{{Name: "reads", Source: "reads"}, {Name: "writes", Source: "writes"}}
	c.Metrics = []MetricBlockConfig{
		{
			ID:            "load",
			QueryRef:      "shared",
			LabelsFromRow: []RowLabelConfig{{Name: "database", Source: "db"}},
			Charts: []ChartConfig{
				{
					Context:   "db.requests",
					Title:     "Traffic",
					Family:    "SQL",
					Units:     "events/s",
					Type:      "stacked",
					Algorithm: "incremental",
					Dims:      totals,
				},
				{
					Context: "db.state",
					Title:   "State",
					Family:  "SQL",
					Units:   "status",
					Dims: []DimensionConfig{
						{
							Name:   "active",
							Source: "state",
							StatusWhen: &StatusWhenConfig{
								In: []string{"active", "running"},
							},
						},
						{Name: "idle", Source: "state", StatusWhen: &StatusWhenConfig{
							Match: "^idle",
						}},
						{Name: "unknown", Source: "missing"},
					},
				},
			},
		},
		{
			ID:       "load_total",
			QueryRef: "shared",
			Charts: []ChartConfig{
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
			ID:    "states",
			Query: "SELECT counts",
			Mode:  "kv",
			KVMode: &KVModeConfig{
				NameCol:  "name",
				ValueCol: "value",
			},
			Charts: []ChartConfig{{
				Context: "states",
				Title:   "States",
				Family:  "SQL",
				Units:   "sessions",
				Type:    "area",
				Dims:    []DimensionConfig{{Name: "open", Source: "open"}, {Name: "closed", Source: "closed"}},
			}},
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

// TestCollector_RowGroupLifecycle follows one row group through missing rows and failed reads.
func TestCollector_RowGroupLifecycle(t *testing.T) {
	c, mock := newMockCollector(t)
	c.Queries = []QueryConfig{{ID: "data", Query: "SELECT counters"}}
	c.Metrics = []MetricBlockConfig{
		{
			ID:            "rates",
			QueryRef:      "data",
			LabelsFromRow: []RowLabelConfig{{Source: "db", Name: "database"}},
			Charts:        []ChartConfig{testChart("counts", "count")},
		},
		{
			ID:     "version",
			Query:  "SELECT version",
			Charts: []ChartConfig{testChart("version", "version")},
		},
	}
	require.NoError(t, c.Init(t.Context()))

	engine, err := chartengine.New()
	require.NoError(t, err)
	rows := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"db", "count"}) }
	expectQueries := func(counters *sqlmock.Rows) {
		mock.ExpectQuery("SELECT counters").WillReturnRows(counters).RowsWillBeClosed()
		mock.ExpectQuery("SELECT version").WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(1))
	}
	// collect returns the value of the only "counts" chart. No cycle may add or remove another.
	var countsID string
	collect := func(counters *sqlmock.Rows) chartengine.UpdateDimensionValue {
		t.Helper()
		expectQueries(counters)
		_, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
		require.NoError(t, err)

		var values []chartengine.UpdateDimensionValue
		for _, action := range chartPlan(t, c, engine).Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				if a.Meta.Context == "sql.pgx_counts" {
					require.Empty(t, countsID, "unexpected chart %s", a.ChartID)
					require.Equal(t, "one", a.Labels["database"])
					countsID = a.ChartID
				}
			case chartengine.UpdateChartAction:
				if a.ChartID == countsID {
					values = a.Values
				}
			case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
				t.Fatalf("unexpected removal %v", a)
			}
		}
		require.Len(t, values, 1)
		return values[0]
	}
	gap := chartengine.UpdateDimensionValue{
		Name:    "count",
		IsEmpty: true,
	}
	count := func(n int64) chartengine.UpdateDimensionValue {
		return chartengine.UpdateDimensionValue{
			Name:    "count",
			Int64:   n,
			Float64: float64(n),
		}
	}

	// Check finds the group. Its value is not published.
	expectQueries(rows().AddRow("one", 9))
	require.NoError(t, c.Check(t.Context()))

	// A later query fails: neither the group "failed" nor the new total may survive.
	mock.ExpectQuery("SELECT counters").WillReturnRows(rows().AddRow("one", 99).AddRow("failed", 7))
	mock.ExpectQuery("SELECT version").WillReturnError(errors.New("late failure"))
	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "late failure")
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	assert.Equal(t, gap, collect(rows()))
	assert.Equal(t, count(4), collect(rows().AddRow("one", 4)))

	// The result breaks after one row: its partial total must not leak into the next cycle.
	broken := rows().AddRow("one", 10).AddRow("one", 20).RowError(1, errors.New("scan interrupted"))
	mock.ExpectQuery("SELECT counters").WillReturnRows(broken).RowsWillBeClosed()
	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "scan interrupted")
	assert.Equal(t, count(3), collect(rows().AddRow("ONE", 3)))

	for range 24 {
		require.Equal(t, gap, collect(rows()))
	}
	assert.Equal(t, count(2), collect(rows().AddRow("ONE", 2)))
}

func TestCollector_ChartLabels(t *testing.T) {
	tests := map[string]struct {
		static  map[string]string
		fromRow []RowLabelConfig
		want    map[string]string
	}{
		"driver only": {
			want: map[string]string{"driver": "pgx"},
		},
		"static labels may replace driver": {
			static: map[string]string{"driver": "PostgreSQL", "env": "prod", "": "no name"},
			want:   map[string]string{"driver": "PostgreSQL", "env": "prod"},
		},
		"row labels win over static labels, and the last one over the others": {
			static:  map[string]string{"database": "default", "env": "prod"},
			fromRow: []RowLabelConfig{{Source: "env", Name: "database"}, {Source: "db", Name: "database"}},
			want:    map[string]string{"driver": "pgx", "database": "sales", "env": "prod"},
		},
		"the reserved measure_field name": {
			fromRow: []RowLabelConfig{{Source: "db", Name: "measure_field"}},
			want:    map[string]string{"driver": "pgx", "measure_field": "sales"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c, mock := newMockCollector(t)
			c.StaticLabels = tc.static
			c.Metrics = []MetricBlockConfig{{
				ID:            "sample",
				Query:         "SELECT data",
				LabelsFromRow: tc.fromRow,
				Charts:        []ChartConfig{testChart("sample", "amount")},
			}}
			require.NoError(t, c.Init(t.Context()))
			mock.ExpectQuery("SELECT data").
				WillReturnRows(sqlmock.NewRows([]string{"db", "env", "amount"}).AddRow("sales", "test", 42))

			_, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			engine, err := chartengine.New()
			require.NoError(t, err)

			var got map[string]string
			for _, action := range chartPlan(t, c, engine).Actions {
				if a, ok := action.(chartengine.CreateChartAction); ok && a.Meta.Context == "sql.pgx_sample" {
					got = a.Labels
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
