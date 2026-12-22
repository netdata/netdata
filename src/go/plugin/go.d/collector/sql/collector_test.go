// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"errors"
	"os"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/sql/sqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		result  func(*sqlmock.ExpectedQuery)
		wantErr string
	}{
		"rows": {
			result: func(q *sqlmock.ExpectedQuery) {
				q.WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(1)).RowsWillBeClosed()
			},
		},
		"no rows": {
			result: func(q *sqlmock.ExpectedQuery) {
				q.WillReturnRows(sqlmock.NewRows([]string{"value"})).RowsWillBeClosed()
			},
		},
		"query fails": {
			result:  func(q *sqlmock.ExpectedQuery) { q.WillReturnError(errors.New("no such table")) },
			wantErr: `metrics[1] ("values") query failed: no such table`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c, mock := newMockCollector(t)
			c.Metrics = []MetricBlockConfig{{
				ID:     "values",
				Query:  "SELECT value",
				Charts: []ChartConfig{testChart("values", "value")},
			}}
			require.NoError(t, c.Init(t.Context()))
			tc.result(mock.ExpectQuery("SELECT value"))

			err := c.Check(t.Context())

			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq, "Check must not publish")
		})
	}
}

func TestCollector_FunctionOnly(t *testing.T) {
	c, _ := newMockCollector(t)
	c.FunctionOnly = true
	c.Functions = []sqlfunc.Config{{ID: "test", Query: "SELECT 1"}}

	require.NoError(t, c.Init(t.Context()))
	// The mock expects no query, so running the Function's query would fail both calls.
	require.NoError(t, c.Check(t.Context()))
	series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)

	assert.Empty(t, series)
	require.NotNil(t, c.ChartTemplateSet())
	assert.Empty(t, c.ChartTemplateSet().Entries())
}

func TestCollector_Collect(t *testing.T) {
	type (
		dims      map[string]any // a whole number, or nil for a gap
		instances map[string]dims
	)
	sessions := testChart("sessions", "active", "idle in transaction")
	byDatabase := []RowLabelConfig{{Source: "db", Name: "database"}}

	tests := map[string]struct {
		block MetricBlockConfig
		rows  *sqlmock.Rows
		want  instances // by the value of the "database" label
	}{
		"columns": {
			block: MetricBlockConfig{
				Charts: []ChartConfig{testChart("io", "reads", "writes"), testChart("uptime", "seconds")},
			},
			rows: sqlmock.NewRows([]string{"reads", "writes", "seconds", "unused"}).
				AddRow("1814", 16, 499906.075943, 5),
			want: instances{
				"": {"reads": 1814, "writes": 16, "seconds": 499906},
			},
		},
		"columns with a missing column": {
			block: MetricBlockConfig{
				Charts: []ChartConfig{testChart("io", "reads", "writes")},
			},
			rows: sqlmock.NewRows([]string{"reads"}).AddRow(1),
			want: instances{
				"": {"reads": 1, "writes": nil},
			},
		},
		"columns with values that are not numbers": {
			block: MetricBlockConfig{
				Charts: []ChartConfig{testChart("values", "null", "text", "nan", "infinity", "true", "yes", "off")},
			},
			rows: sqlmock.NewRows([]string{"null", "text", "nan", "infinity", "true", "yes", "off"}).
				AddRow(nil, "n/a", "NaN", "-Infinity", true, "YES", "off"),
			want: instances{
				"": {"null": 0, "text": 0, "nan": 0, "infinity": 0, "true": 1, "yes": 1, "off": 0},
			},
		},
		"row labels make one instance each": {
			block: MetricBlockConfig{
				LabelsFromRow: byDatabase,
				Charts:        []ChartConfig{testChart("locks", "locks")},
			},
			rows: sqlmock.NewRows([]string{"db", "locks"}).AddRow("sales", 3).AddRow("stock", 0),
			want: instances{
				"sales": {"locks": 3},
				"stock": {"locks": 0},
			},
		},
		"rows with equal labels add up": {
			block: MetricBlockConfig{
				LabelsFromRow: byDatabase,
				Charts:        []ChartConfig{testChart("time", "seconds")},
			},
			rows: sqlmock.NewRows([]string{"db", "seconds"}).
				AddRow("Sales DB", 574.9).AddRow("stock", 1).AddRow("sales.db", 574.9).AddRow("SALES_DB", nil),
			want: instances{
				"Sales DB": {"seconds": 1148},
				"stock":    {"seconds": 1},
			},
		},
		"rows without the label column are ignored": {
			block: MetricBlockConfig{
				LabelsFromRow: byDatabase,
				Charts:        []ChartConfig{testChart("locks", "locks")},
			},
			rows: sqlmock.NewRows([]string{"locks"}).AddRow(3),
			want: instances{},
		},
		"kv": {
			block: MetricBlockConfig{
				Mode: " KV ",
				KVMode: &KVModeConfig{
					NameCol:  "state",
					ValueCol: "count",
				},
				Charts: []ChartConfig{sessions},
			},
			rows: sqlmock.NewRows([]string{"state", "count"}).
				AddRow("active", 1).AddRow("not a dimension", 9).AddRow("active", 4),
			want: instances{
				"": {"active": 5, "idle in transaction": nil},
			},
		},
		"kv without the value column": {
			block: MetricBlockConfig{
				Mode: "kv",
				KVMode: &KVModeConfig{
					NameCol:  "state",
					ValueCol: "count",
				},
				Charts: []ChartConfig{sessions},
			},
			rows: sqlmock.NewRows([]string{"state"}).AddRow("active"),
			want: instances{
				"": {"active": nil, "idle in transaction": nil},
			},
		},
		"status is 1 when any row matches": {
			block: MetricBlockConfig{
				Charts: []ChartConfig{{
					Title:   "State",
					Context: "state",
					Family:  "state",
					Units:   "status",
					Dims: []DimensionConfig{
						{Name: "equals", Source: "state", StatusWhen: &StatusWhenConfig{
							Equals: "active",
						}},
						{Name: "in", Source: "state", StatusWhen: &StatusWhenConfig{
							In: []string{"x", "idle"},
						}},
						{Name: "match", Source: "state", StatusWhen: &StatusWhenConfig{
							Match: "^act",
						}},
						{Name: "none", Source: "state", StatusWhen: &StatusWhenConfig{
							Equals: "Active",
						}},
						{Name: "no column", Source: "status", StatusWhen: &StatusWhenConfig{
							Equals: "active",
						}},
					},
				}},
			},
			rows: sqlmock.NewRows([]string{"state"}).AddRow("idle").AddRow("active").AddRow("active"),
			want: instances{
				"": {"equals": 1, "in": 1, "match": 1, "none": 0, "no column": nil},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c, mock := newMockCollector(t)
			tc.block.ID, tc.block.Query = "block", "SELECT data"
			c.Metrics = []MetricBlockConfig{tc.block}
			require.NoError(t, c.Init(t.Context()))
			mock.ExpectQuery("SELECT data").WillReturnRows(tc.rows).RowsWillBeClosed()

			_, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			engine, err := chartengine.New()
			require.NoError(t, err)

			got := make(instances)
			labels := make(map[string]map[string]string)
			var timings []string
			for _, action := range chartPlan(t, c, engine).Actions {
				switch a := action.(type) {
				case chartengine.CreateChartAction:
					labels[a.ChartID] = a.Labels
				case chartengine.UpdateChartAction:
					chart := labels[a.ChartID]
					require.Equal(t, "pgx", chart["driver"])
					if id, ok := chart["query_id"]; ok {
						timings = append(timings, id)
						continue
					}
					instance := chart["database"]
					if got[instance] == nil {
						got[instance] = make(dims)
					}
					for _, value := range a.Values {
						require.NotContains(t, got[instance], value.Name)
						if value.IsEmpty {
							got[instance][value.Name] = nil
						} else {
							got[instance][value.Name] = int(value.Int64)
						}
					}
				}
			}
			assert.Equal(t, tc.want, got)
			assert.Equal(t, []string{"block"}, timings)
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	t.Run("before Init", func(t *testing.T) {
		assert.NotPanics(t, func() { New().Cleanup(t.Context()) })
	})
	t.Run("closes the connection once", func(t *testing.T) {
		c, mock := newMockCollector(t)
		mock.ExpectClose()

		c.Cleanup(t.Context())
		assert.Nil(t, c.db)
		assert.NotPanics(t, func() { c.Cleanup(t.Context()) })
	})
}

// newMockCollector returns a collector that is already connected to a mock database.
func newMockCollector(t *testing.T) (*Collector, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	c := New()
	c.Driver = driverPostgres
	c.DSN = "mock"
	c.db = db
	t.Cleanup(func() {
		assert.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	})
	return c, mock
}

// testChart returns a chart with one dimension per source, named like it.
func testChart(context string, sources ...string) ChartConfig {
	chart := ChartConfig{
		Title:   context,
		Context: context,
		Family:  context,
		Units:   "units",
	}
	for _, source := range sources {
		chart.Dims = append(chart.Dims, DimensionConfig{
			Name:   source,
			Source: source,
		})
	}
	return chart
}

func chartPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	attempt, err := engine.PreparePlanWithOptions(
		c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()),
		chartengine.PlanOptions{
			TemplateSet: c.ChartTemplateSet(),
		},
	)
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}
