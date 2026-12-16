// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"os"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init_ConfigValidation(t *testing.T) {
	tests := map[string]struct {
		setup    func(*Collector)
		wantFail bool
	}{
		"no metrics fails": {
			setup: func(c *Collector) {
				c.Driver = "pgx"
				c.DSN = "postgres://user:pass@localhost/db"
				// no metrics, function_only not set
			},
			wantFail: true,
		},
		"metrics only succeeds": {
			setup: func(c *Collector) {
				c.Driver = "pgx"
				c.DSN = "postgres://user:pass@localhost/db"
				c.Metrics = []ConfigMetricBlock{{
					ID:    "test",
					Mode:  "columns",
					Query: "SELECT 1 AS val",
					Charts: []ConfigChartConfig{{
						Title: "test", Context: "test", Family: "test", Units: "x",
						Dims: []ConfigDimConfig{{Name: "val", Source: "val"}},
					}},
				}}
			},
			wantFail: false,
		},
		"function_only with functions succeeds": {
			setup: func(c *Collector) {
				c.Driver = "pgx"
				c.DSN = "postgres://user:pass@localhost/db"
				c.FunctionOnly = true
				c.Functions = []ConfigFunction{{ID: "test", Query: "SELECT 1"}}
			},
			wantFail: false,
		},
		"function_only without functions fails": {
			setup: func(c *Collector) {
				c.Driver = "pgx"
				c.DSN = "postgres://user:pass@localhost/db"
				c.FunctionOnly = true
				// no functions
			},
			wantFail: true,
		},
		"function_only with metrics fails": {
			setup: func(c *Collector) {
				c.Driver = "pgx"
				c.DSN = "postgres://user:pass@localhost/db"
				c.FunctionOnly = true
				c.Functions = []ConfigFunction{{ID: "func", Query: "SELECT 1"}}
				c.Metrics = []ConfigMetricBlock{{
					ID:    "test",
					Mode:  "columns",
					Query: "SELECT 1 AS val",
					Charts: []ConfigChartConfig{{
						Title: "test", Context: "test", Family: "test", Units: "x",
						Dims: []ConfigDimConfig{{Name: "val", Source: "val"}},
					}},
				}}
			},
			wantFail: true,
		},
		"combined metrics and functions succeeds": {
			setup: func(c *Collector) {
				c.Driver = "pgx"
				c.DSN = "postgres://user:pass@localhost/db"
				c.Metrics = []ConfigMetricBlock{{
					ID:    "test",
					Mode:  "columns",
					Query: "SELECT 1 AS val",
					Charts: []ConfigChartConfig{{
						Title: "test", Context: "test", Family: "test", Units: "x",
						Dims: []ConfigDimConfig{{Name: "val", Source: "val"}},
					}},
				}}
				c.Functions = []ConfigFunction{{ID: "func", Query: "SELECT 1"}}
			},
			wantFail: false,
		},
		"missing driver fails": {
			setup: func(c *Collector) {
				c.Driver = ""
				c.DSN = "postgres://user:pass@localhost/db"
				c.FunctionOnly = true
				c.Functions = []ConfigFunction{{ID: "test", Query: "SELECT 1"}}
			},
			wantFail: true,
		},
		"missing dsn fails": {
			setup: func(c *Collector) {
				c.Driver = "pgx"
				c.DSN = ""
				c.FunctionOnly = true
				c.Functions = []ConfigFunction{{ID: "test", Query: "SELECT 1"}}
			},
			wantFail: true,
		},
		"azure_ad with unsupported driver fails": {
			setup: func(c *Collector) {
				c.Driver = "mysql"
				c.DSN = "user:pass@tcp(localhost:3306)/"
				c.FunctionOnly = true
				c.Functions = []ConfigFunction{{ID: "test", Query: "SELECT 1"}}
				c.CloudAuth.Provider = "azure_ad"
				c.CloudAuth.AzureAD = &cloudauth.AzureADAuthConfig{
					Mode: "default",
				}
			},
			wantFail: true,
		},
		"azure_ad service principal missing secret fails": {
			setup: func(c *Collector) {
				c.Driver = "pgx"
				c.DSN = "postgres://user@localhost/db"
				c.FunctionOnly = true
				c.Functions = []ConfigFunction{{ID: "test", Query: "SELECT 1"}}
				c.CloudAuth.Provider = "azure_ad"
				c.CloudAuth.AzureAD = &cloudauth.AzureADAuthConfig{
					Mode: "service_principal",
					ModeServicePrincipal: &cloudauth.AzureADModeServicePrincipalConfig{
						TenantID: "tenant",
						ClientID: "client",
					},
				}
			},
			wantFail: true,
		},
		"azuresql driver accepted": {
			setup: func(c *Collector) {
				c.Driver = "azuresql"
				c.DSN = "sqlserver://example.database.windows.net?database=master&fedauth=ActiveDirectoryDefault"
				c.FunctionOnly = true
				c.Functions = []ConfigFunction{{ID: "test", Query: "SELECT 1"}}
			},
			wantFail: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			tc.setup(c)

			err := c.Init(context.Background())

			if tc.wantFail {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Check_FunctionOnly(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	c := New()
	c.db = db
	c.Driver = "pgx"
	c.DSN = "postgres://user:pass@localhost/db"
	c.FunctionOnly = true
	c.Functions = []ConfigFunction{{ID: "test", Query: "SELECT 1"}}

	require.NoError(t, c.Init(context.Background()))

	// Check should succeed without collecting metrics
	err = c.Check(context.Background())
	assert.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestCollector_Collect_FunctionOnly(t *testing.T) {
	db, _, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	c := New()
	c.db = db
	c.Driver = "pgx"
	c.DSN = "postgres://user:pass@localhost/db"
	c.FunctionOnly = true
	c.Functions = []ConfigFunction{{ID: "test", Query: "SELECT 1"}}

	require.NoError(t, c.Init(context.Background()))

	series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Empty(t, series)
	require.NotNil(t, c.ChartTemplateSet())
	assert.Empty(t, c.ChartTemplateSet().Entries())
}

func TestCollector_Cleanup(t *testing.T) {
	tests := map[string]func(t *testing.T) (collr *Collector, cleanup func()){
		"db connection not initialized": func(t *testing.T) (collr *Collector, cleanup func()) {
			return New(), func() {}
		},
		"db connection initialized": func(t *testing.T) (collr *Collector, cleanup func()) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)

			mock.ExpectClose()
			collr = New()
			collr.db = db
			cleanup = func() { _ = db.Close() }

			return collr, cleanup
		},
	}

	for name, prepare := range tests {
		t.Run(name, func(t *testing.T) {
			collr, cleanup := prepare(t)
			defer cleanup()

			assert.NotPanics(t, func() { collr.Cleanup(context.Background()) })
			assert.Nil(t, collr.db)
		})
	}
}

func TestCollector_Check(t *testing.T) {
	const query = "SELECT 1 AS value"

	tests := map[string]struct {
		prepareMock func(t *testing.T, m sqlmock.Sqlmock)
		wantFail    bool
	}{
		"success when metrics collected": {
			wantFail: false,
			prepareMock: func(t *testing.T, m sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"value"}).AddRow("1")
				m.ExpectQuery(query).WillReturnRows(rows).RowsWillBeClosed()
			},
		},
		"empty result still has a query duration": {
			prepareMock: func(t *testing.T, m sqlmock.Sqlmock) {
				m.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"value"})).RowsWillBeClosed()
			},
		},
		"error when query fails": {
			wantFail: true,
			prepareMock: func(t *testing.T, m sqlmock.Sqlmock) {
				m.ExpectQuery(query).WillReturnError(assert.AnError)
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(
				sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual),
			)
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			collr := New()
			collr.db = db
			collr.Driver = "pgx"
			collr.DSN = "postgres://user:pass@localhost/db"
			collr.Metrics = []ConfigMetricBlock{
				{
					ID:    "m1",
					Mode:  "columns",
					Query: query,
					Charts: []ConfigChartConfig{
						{
							Title:   "test",
							Context: "pg.test",
							Family:  "test",
							Units:   "events",
							Dims: []ConfigDimConfig{
								{Name: "value", Source: "value"},
							},
						},
					},
				},
			}

			require.NoError(t, collr.Init(context.Background()))

			test.prepareMock(t, mock)

			if test.wantFail {
				assert.Error(t, collr.Check(context.Background()))
			} else {
				assert.NoError(t, collr.Check(context.Background()))
			}
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestCollector_Collect(t *testing.T) {

	type testCase struct {
		prepare func(t *testing.T, mock sqlmock.Sqlmock, coll *Collector)
		label   string
		want    map[string]map[string]int64
	}

	tests := map[string]testCase{
		"columns: metric columns without labels (bgwriter-like)": {
			prepare: func(t *testing.T, mock sqlmock.Sqlmock, coll *Collector) {
				query := `
SELECT
  checkpoints_timed,
  checkpoints_req,
  checkpoint_write_time,
  checkpoint_sync_time,
  buffers_checkpoint_bytes,
  buffers_clean_bytes,
  maxwritten_clean,
  buffers_backend_bytes,
  buffers_backend_fsync,
  buffers_alloc_bytes
`
				rows := sqlmock.NewRows([]string{
					"checkpoints_timed",
					"checkpoints_req",
					"checkpoint_write_time",
					"checkpoint_sync_time",
					"buffers_checkpoint_bytes",
					"buffers_clean_bytes",
					"maxwritten_clean",
					"buffers_backend_bytes",
					"buffers_backend_fsync",
					"buffers_alloc_bytes",
				}).AddRow(
					"1814",
					"16",
					"167",
					"47",
					"32768",
					"0",
					"0",
					"0",
					"0",
					"27295744",
				)

				mock.ExpectQuery(query).WillReturnRows(rows).RowsWillBeClosed()

				coll.Driver = "pgx"
				coll.DSN = "postgres://user:pass@localhost/db"
				coll.Metrics = []ConfigMetricBlock{
					{
						ID:    "bgwriter",
						Mode:  "columns",
						Query: query,
						Charts: []ConfigChartConfig{
							{
								Title:   "bgwriter",
								Context: "pg.bgwriter",
								Family:  "bgwriter",
								Units:   "bytes",
								Dims: []ConfigDimConfig{
									{Name: "checkpoints_timed", Source: "checkpoints_timed"},
									{Name: "checkpoints_req", Source: "checkpoints_req"},
									{Name: "checkpoint_write_time", Source: "checkpoint_write_time"},
									{Name: "checkpoint_sync_time", Source: "checkpoint_sync_time"},
									{Name: "buffers_checkpoint_bytes", Source: "buffers_checkpoint_bytes"},
									{Name: "buffers_clean_bytes", Source: "buffers_clean_bytes"},
									{Name: "maxwritten_clean", Source: "maxwritten_clean"},
									{Name: "buffers_backend_bytes", Source: "buffers_backend_bytes"},
									{Name: "buffers_backend_fsync", Source: "buffers_backend_fsync"},
									{Name: "buffers_alloc_bytes", Source: "buffers_alloc_bytes"},
								},
							},
						},
					},
				}
			},
			want: map[string]map[string]int64{
				"": {
					"checkpoints_timed": 1814, "checkpoints_req": 16, "checkpoint_write_time": 167, "checkpoint_sync_time": 47,
					"buffers_checkpoint_bytes": 32768, "buffers_clean_bytes": 0, "maxwritten_clean": 0,
					"buffers_backend_bytes": 0, "buffers_backend_fsync": 0, "buffers_alloc_bytes": 27295744,
				},
			},
		},

		"columns: metrics as columns with label (datname)": {
			prepare: func(t *testing.T, mock sqlmock.Sqlmock, coll *Collector) {
				query := `
SELECT
  datname,
  confl_tablespace,
  confl_lock,
  confl_snapshot,
  confl_bufferpin,
  confl_deadlock
`
				rows := sqlmock.NewRows([]string{
					"datname",
					"confl_tablespace",
					"confl_lock",
					"confl_snapshot",
					"confl_bufferpin",
					"confl_deadlock",
				}).
					AddRow("postgres", "0", "0", "0", "0", "0").
					AddRow("production", "0", "0", "0", "0", "0")

				mock.ExpectQuery(query).WillReturnRows(rows).RowsWillBeClosed()

				coll.Driver = "pgx"
				coll.DSN = "postgres://user:pass@localhost/db"
				coll.Metrics = []ConfigMetricBlock{
					{
						ID:    "conflicts",
						Mode:  "columns",
						Query: query,
						LabelsFromRow: []ConfigLabelFromRow{
							{Source: "datname", Name: "db"},
						},
						Charts: []ConfigChartConfig{
							{
								Title:   "conflicts",
								Context: "pg.conflicts",
								Family:  "conflicts",
								Units:   "conflicts",
								Dims: []ConfigDimConfig{
									{Name: "confl_tablespace", Source: "confl_tablespace"},
									{Name: "confl_lock", Source: "confl_lock"},
									{Name: "confl_snapshot", Source: "confl_snapshot"},
									{Name: "confl_bufferpin", Source: "confl_bufferpin"},
									{Name: "confl_deadlock", Source: "confl_deadlock"},
								},
							},
						},
					},
				}
			},
			label: "db",
			want: map[string]map[string]int64{
				"postgres": {
					"confl_tablespace": 0,
					"confl_lock":       0,
					"confl_snapshot":   0,
					"confl_bufferpin":  0,
					"confl_deadlock":   0,
				},
				"production": {
					"confl_tablespace": 0,
					"confl_lock":       0,
					"confl_snapshot":   0,
					"confl_bufferpin":  0,
					"confl_deadlock":   0,
				},
			},
		},

		"columns: single column table": {
			prepare: func(t *testing.T, mock sqlmock.Sqlmock, coll *Collector) {
				query := `SELECT extract`
				rows := sqlmock.NewRows([]string{"extract"}).
					AddRow("499906.075943")

				mock.ExpectQuery(query).WillReturnRows(rows).RowsWillBeClosed()

				coll.Driver = "pgx"
				coll.DSN = "postgres://user:pass@localhost/db"
				coll.Metrics = []ConfigMetricBlock{
					{
						ID:    "uptime",
						Mode:  "columns",
						Query: query,
						Charts: []ConfigChartConfig{
							{
								Title:   "uptime",
								Context: "pg.uptime",
								Family:  "uptime",
								Units:   "seconds",
								Dims: []ConfigDimConfig{
									{Name: "extract", Source: "extract"},
								},
							},
						},
					},
				}
			},
			want: map[string]map[string]int64{"": {"extract": 499906}},
		},

		"kv: metric names as row keys (state -> count)": {
			prepare: func(t *testing.T, mock sqlmock.Sqlmock, coll *Collector) {
				query := `
SELECT
  state,
  count
`
				rows := sqlmock.NewRows([]string{"state", "count"}).
					AddRow("active", "1").
					AddRow("idle", "14").
					AddRow("idle in transaction", "7").
					AddRow("idle in transaction (aborted)", "1").
					AddRow("fastpath function call", "1").
					AddRow("disabled", "1")

				mock.ExpectQuery(query).WillReturnRows(rows).RowsWillBeClosed()

				coll.Driver = "pgx"
				coll.DSN = "postgres://user:pass@localhost/db"
				coll.Metrics = []ConfigMetricBlock{
					{
						ID:    "activity_states",
						Mode:  "kv",
						Query: query,
						KVMode: &ConfigKVMode{
							NameCol:  "state",
							ValueCol: "count",
						},
						Charts: []ConfigChartConfig{
							{
								Title:   "activity states",
								Context: "pg.activity_states",
								Family:  "activity states",
								Units:   "events",
								Dims: []ConfigDimConfig{
									{Name: "active", Source: "active"},
									{Name: "idle", Source: "idle"},
									{Name: "idle_in_transaction", Source: "idle in transaction"},
									{Name: "idle_in_transaction_aborted", Source: "idle in transaction (aborted)"},
									{Name: "fastpath_function_call", Source: "fastpath function call"},
									{Name: "disabled", Source: "disabled"},
								},
							},
						},
					},
				}
			},
			want: map[string]map[string]int64{
				"": {
					"active":                      1,
					"idle":                        14,
					"idle_in_transaction":         7,
					"idle_in_transaction_aborted": 1,
					"fastpath_function_call":      1,
					"disabled":                    1,
				},
			},
		},

		"columns: state-type metric with label from state": {
			prepare: func(t *testing.T, mock sqlmock.Sqlmock, coll *Collector) {
				query := `
SELECT
  datname,
  state,
  xact_running_time,
  query_running_time
`
				rows := sqlmock.NewRows([]string{
					"datname",
					"state",
					"xact_running_time",
					"query_running_time",
				}).
					AddRow("some_db", "idle in transaction", "574.530219", "574.315061").
					AddRow("some_db", "idle in transaction", "574.867167", "574.330322").
					AddRow("postgres", "active", "0.000000", "0.000000").
					AddRow("some_db", "idle in transaction", "574.807256", "574.377105").
					AddRow("some_db", "idle in transaction", "574.680244", "574.357246").
					AddRow("some_db", "idle in transaction", "574.800283", "574.330328").
					AddRow("some_db", "idle in transaction", "574.396730", "574.290165").
					AddRow("some_db", "idle in transaction", "574.665428", "574.337164")

				mock.ExpectQuery(query).WillReturnRows(rows).RowsWillBeClosed()

				coll.Driver = "pgx"
				coll.DSN = "postgres://user:pass@localhost/db"
				coll.Metrics = []ConfigMetricBlock{
					{
						ID:    "xact_state",
						Mode:  "columns",
						Query: query,
						LabelsFromRow: []ConfigLabelFromRow{
							{Source: "state", Name: "state"},
						},
						Charts: []ConfigChartConfig{
							{
								Title:   "activity",
								Context: "pg.activity",
								Family:  "activity",
								Units:   "seconds",
								Dims: []ConfigDimConfig{
									{Name: "xact_running_time", Source: "xact_running_time"},
									{Name: "query_running_time", Source: "query_running_time"},
								},
							},
						},
					},
				}
			},
			label: "state",
			want: map[string]map[string]int64{
				"idle in transaction": {"xact_running_time": 4018, "query_running_time": 4018},
				"active":              {"xact_running_time": 0, "query_running_time": 0},
			},
		},

		"columns: state-type metric with state mapped to metrics": {
			prepare: func(t *testing.T, mock sqlmock.Sqlmock, coll *Collector) {
				query := `
SELECT
  datname,
  state,
  xact_running_time,
  query_running_time
`
				rows := sqlmock.NewRows([]string{
					"datname",
					"state",
					"xact_running_time",
					"query_running_time",
				}).
					AddRow("some_db", "idle in transaction", "574.530219", "574.315061").
					AddRow("some_db", "idle in transaction", "574.867167", "574.330322").
					AddRow("postgres", "active", "0.000000", "0.000000").
					AddRow("some_db", "idle in transaction", "574.807256", "574.377105").
					AddRow("some_db", "idle in transaction", "574.680244", "574.357246").
					AddRow("some_db", "idle in transaction", "574.800283", "574.330328").
					AddRow("some_db", "idle in transaction", "574.396730", "574.290165").
					AddRow("some_db", "idle in transaction", "574.665428", "574.337164")

				mock.ExpectQuery(query).WillReturnRows(rows).RowsWillBeClosed()

				coll.Driver = "pgx"
				coll.DSN = "postgres://user:pass@localhost/db"
				coll.Metrics = []ConfigMetricBlock{
					{
						ID:    "xact_state_map",
						Mode:  "columns",
						Query: query,
						Charts: []ConfigChartConfig{
							{
								Title:   "activity",
								Context: "pg.activity",
								Family:  "activity",
								Units:   "status",
								Dims: []ConfigDimConfig{
									{
										Name:   "state_active",
										Source: "state",
										StatusWhen: &ConfigStatusWhen{
											Equals: "active",
										},
									},
									{
										Name:   "state_idle_in_transaction",
										Source: "state",
										StatusWhen: &ConfigStatusWhen{
											Equals: "idle in transaction",
										},
									},
								},
							},
						},
					},
				}
			},
			want: map[string]map[string]int64{"": {"state_active": 1, "state_idle_in_transaction": 1}},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			coll := New()
			coll.db = db

			tt.prepare(t, mock, coll)

			require.NoError(t, coll.Init(context.Background()))

			_, err = collecttest.CollectScalarSeries(coll, metrix.ReadFlatten())
			require.NoError(t, err)
			collecttest.AssertChartCoverage(t, coll, collecttest.ChartCoverageExpectation{})
			engine, err := chartengine.New()
			require.NoError(t, err)
			plan := chartPlan(t, coll, engine)
			labels := make(map[string]map[string]string)
			got := make(map[string]map[string]int64)
			var timings int
			for _, action := range plan.Actions {
				switch a := action.(type) {
				case chartengine.CreateChartAction:
					labels[a.ChartID] = a.Labels
				case chartengine.UpdateChartAction:
					instance := labels[a.ChartID]
					require.Equal(t, "pgx", instance["driver"])
					if id := instance["query_id"]; id != "" {
						timings++
						assert.Equal(t, coll.Metrics[0].ID, id)
						require.Len(t, a.Values, 1)
						assert.Equal(t, "duration", a.Values[0].Name)
						assert.False(t, a.Values[0].IsEmpty)
						assert.GreaterOrEqual(t, a.Values[0].Int64, int64(0))
						continue
					}
					key := instance[tt.label]
					require.NotContains(t, got, key)
					got[key] = make(map[string]int64)
					for _, v := range a.Values {
						require.False(t, v.IsEmpty, v.Name)
						got[key][v.Name] = v.Int64
					}
				}
			}
			assert.Equal(t, 1, timings)
			assert.Equal(t, tt.want, got)

			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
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

func TestRedactDSN(t *testing.T) {
	tests := map[string]struct {
		input    string
		expected string
	}{
		"simple user:pass@host": {
			input:    "user:password@localhost",
			expected: "user:****@localhost",
		},
		"simple user:pass@host:port": {
			input:    "user:password@localhost:5432",
			expected: "user:****@localhost:5432",
		},
		"no credentials just host": {
			input:    "localhost:5432",
			expected: "localhost:5432",
		},
		"URL without credentials": {
			input:    "postgresql://localhost/dbname",
			expected: "postgresql://localhost/dbname",
		},
		"colon in host but no password": {
			input:    "localhost:5432/db",
			expected: "localhost:5432/db",
		},
		"empty string": {
			input:    "",
			expected: "",
		},
		"just scheme": {
			input:    "postgresql://",
			expected: "postgresql://",
		},
		"simple user@host (no password)": {
			input:    "user@localhost",
			expected: "****@localhost",
		},
		"postgresql URL with password": {
			input:    "postgresql://user:password@localhost/dbname",
			expected: "postgresql://user:****@localhost/dbname",
		},
		"postgresql URL with password and port": {
			input:    "postgresql://user:password@localhost:5432/dbname",
			expected: "postgresql://user:****@localhost:5432/dbname",
		},
		"postgresql URL without password": {
			input:    "postgresql://user@localhost/dbname",
			expected: "postgresql://****@localhost/dbname",
		},
		"mysql URL with password": {
			input:    "mysql://root:secret@localhost:3306/mydb",
			expected: "mysql://root:****@localhost:3306/mydb",
		},
		"postgres URL with complex password": {
			input:    "postgres://admin:p@ss:w0rd@localhost/db",
			expected: "postgres://admin:****@localhost/db",
		},
		"URL with query params": {
			input:    "postgresql://user:pass@localhost/db?sslmode=disable",
			expected: "postgresql://user:****@localhost/db?sslmode=disable",
		},
		"user with special chars in password": {
			input:    "user:p@ssw0rd!@localhost",
			expected: "user:****@localhost",
		},
		"redis URL": {
			input:    "redis://user:password@localhost:6379/0",
			expected: "redis://user:****@localhost:6379/0",
		},
		"mongodb URL": {
			input:    "mongodb://admin:secret@localhost:27017/mydb",
			expected: "mongodb://admin:****@localhost:27017/mydb",
		},
		"URL with IP address": {
			input:    "postgresql://user:pass@192.168.1.1:5432/db",
			expected: "postgresql://user:****@192.168.1.1:5432/db",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := redactDSN(tc.input)

			assert.Equal(t, tc.expected, got)
		})
	}
}
