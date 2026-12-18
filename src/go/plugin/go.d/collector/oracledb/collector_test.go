// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"bufio"
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataVer2130XESysMetric, _  = os.ReadFile("testdata/v21.3.0-xe/sysmetric.txt")
	dataVer2130XESysStat, _    = os.ReadFile("testdata/v21.3.0-xe/sysstat.txt")
	dataVer2130XETablespace, _ = os.ReadFile("testdata/v21.3.0-xe/tablespace.txt")
	dataVer2130XEWaitClass, _  = os.ReadFile("testdata/v21.3.0-xe/wait_class.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":          dataConfigJSON,
		"dataConfigYAML":          dataConfigYAML,
		"dataVer2130XESysMetric":  dataVer2130XESysMetric,
		"dataVer2130XESysStat":    dataVer2130XESysStat,
		"dataVer2130XETablespace": dataVer2130XETablespace,
		"dataVer2130XEWaitClass":  dataVer2130XEWaitClass,
	} {
		require.NotNil(t, data, name)
		if !strings.HasPrefix(name, "dataConfig") {
			_, err := prepareMockRows(data)
			require.NoError(t, err, fmt.Sprintf("prepare mock rows: %s", name))
		}
	}
}

func TestRegistration(t *testing.T) {
	creator, ok := collectorapi.DefaultRegistry.Lookup("oracledb")
	require.True(t, ok)
	require.NotNil(t, creator.CreateV2)
	require.NotNil(t, creator.MethodHandler)
	require.NotNil(t, creator.SharedFunctions)
	require.IsType(t, &Collector{}, creator.CreateV2())
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.ErrorContains(t, c.Init(t.Context()), "dsn required")
	c.Cleanup(t.Context())
	c.DSN = "oracle://test@localhost:1521/XE"
	require.NoError(t, c.Init(t.Context()))
	assert.NotNil(t, c.MetricStore())
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(t *testing.T, m sqlmock.Sqlmock)
		wantErr string
	}{
		"all views": {prepare: expectXE},
		"no rows": {
			prepare: func(t *testing.T, m sqlmock.Sqlmock) { expectRows(t, m, nil, nil, nil, nil) },
			wantErr: "no metrics",
		},
		"missing grant": {
			prepare: func(t *testing.T, m sqlmock.Sqlmock) {
				mockExpect(t, m, querySysMetrics, dataVer2130XESysMetric)
				mockExpect(t, m, querySysStat, dataVer2130XESysStat)
				mockExpect(t, m, queryWaitClass, dataVer2130XEWaitClass)
				m.ExpectQuery(queryTablespace).WillReturnError(errors.New("access denied"))
			},
			wantErr: "access denied",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			tt.prepare(t, m)
			err := c.Check(t.Context())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			assert.Empty(t, readings(c))
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c, m := mockCollector(t)
	c.Vnode = "configured-node"
	expectXE(t, m)
	require.NoError(t, collectCycle(c, t.Context()))
	// The job owns the configured vnode. The collector does not generate additional hosts.
	assert.Nil(t, c.VirtualNode())
	assert.Equal(t, []metrix.HostScope{{}}, c.MetricStore().Read().HostScopes())
	assert.Equal(t, map[string]float64{
		"sysmetric_active_sessions":           93,
		"sysmetric_buffer_hit_ratio":          100000,
		"sysmetric_cursor_hit_ratio":          377385,
		"sysmetric_wait_time_ratio":           0,
		"sysmetric_library_hit_ratio":         98779,
		"sysmetric_row_hit_ratio":             99640,
		"sysmetric_sql_response_time":         247,
		"sysmetric_sessions":                  142000,
		"sysmetric_session_limit":             7274,
		"sysstat_enqueue_timeouts":            229,
		"sysstat_executes":                    4066130,
		"sysstat_logons":                      8717,
		"sysstat_current_logons":              93,
		"sysstat_parses":                      1251128,
		"sysstat_read_bytes":                  538132480,
		"sysstat_reads":                       65690,
		"sysstat_write_bytes":                 785661952,
		"sysstat_writes":                      95906,
		"sysstat_disk_sorts":                  0,
		"sysstat_memory_sorts":                220071,
		"sysstat_long_scans":                  998,
		"sysstat_short_scans":                 798515,
		"sysstat_commits":                     16056,
		"sysstat_rollbacks":                   2,
		"sysstat_gc_blocks_corrupted":         0,
		"sysstat_gc_blocks_lost":              0,
		"tablespace_avail/SYSAUX":             33662762496,
		"tablespace_used/SYSAUX":              697237504,
		"tablespace_utilization/SYSAUX":       2029,
		"tablespace_avail/SYSTEM":             32950320640,
		"tablespace_used/SYSTEM":              1409679360,
		"tablespace_utilization/SYSTEM":       4102,
		"tablespace_avail/UNDOTBS1":           34348203520,
		"tablespace_used/UNDOTBS1":            11796480,
		"tablespace_utilization/UNDOTBS1":     34,
		"tablespace_avail/USERS":              34357181952,
		"tablespace_used/USERS":               2818048,
		"tablespace_utilization/USERS":        8,
		"wait_class_wait_time/Administrative": 0,
		"wait_class_wait_time/Commit":         0,
		"wait_class_wait_time/Concurrency":    87,
		"wait_class_wait_time/Configuration":  101,
		"wait_class_wait_time/Network":        0,
		"wait_class_wait_time/Other":          899,
		"wait_class_wait_time/Scheduler":      923,
		"wait_class_wait_time/System I/O":     2,
		"wait_class_wait_time/User I/O":       43,
	}, readings(c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_ProbeGaps(t *testing.T) {
	c, m := mockCollector(t)
	expectXE(t, m)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// Only one reading survives the probe. No value from Check may be repeated.
	expectRows(t, m, []byte("METRIC_NAME|VALUE\nSession Count|8"), nil, nil, nil)
	plan := collecttest.CollectPlan(t, c, engine)
	var values []int64
	var waitChart string
	var spaceCharts []string
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			if a.Labels["wait_class"] == "System I/O" {
				waitChart = a.ChartID
			}
			if a.Labels["tablespace"] == "SYSTEM" {
				spaceCharts = append(spaceCharts, a.ChartID)
				assert.Equal(t, "enabled", a.Labels["autoextend_status"])
			}
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if !v.IsEmpty {
					values = append(values, v.Int64)
				}
			}
		}
	}
	assert.Equal(t, []int64{8000}, values)
	assert.NotEmpty(t, waitChart)
	assert.Len(t, spaceCharts, 2)

	// Go beyond both the engine's default expiry and the store's series retention.
	for range 12 {
		expectRows(t, m, dataVer2130XESysMetric, nil, nil, nil)
		plan = collecttest.CollectPlan(t, c, engine)
		for _, action := range plan.Actions {
			assert.IsType(t, chartengine.UpdateChartAction{}, action)
		}
	}
	assert.Empty(t, c.metrics.spaceLabels, "missing tablespaces must leave the label cache")
	expectXE(t, m)
	plan = collecttest.CollectPlan(t, c, engine)
	var recovered []string
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		require.True(t, ok, "unexpected chart action %T", action)
		recovered = append(recovered, update.ChartID)
		for _, v := range update.Values {
			assert.False(t, v.IsEmpty, update.ChartID)
		}
	}

	assert.Contains(t, recovered, waitChart)
	assert.Subset(t, recovered, spaceCharts)
}

func TestCollector_AbortAndRecover(t *testing.T) {
	for name, tt := range map[string]struct {
		prepare func(t *testing.T, m sqlmock.Sqlmock)
		wantErr string
	}{
		"query failure": {
			prepare: func(t *testing.T, m sqlmock.Sqlmock) {
				m.ExpectQuery(querySysMetrics).WillReturnError(errors.New("connection lost"))
			},
			wantErr: "connection lost",
		},
		"invalid metric": {
			prepare: func(t *testing.T, m sqlmock.Sqlmock) {
				mockExpect(t, m, querySysMetrics, []byte("METRIC_NAME|VALUE\nSession Count|not a number"))
			},
			wantErr: "Session Count",
		},
		"invalid activity": {
			prepare: func(t *testing.T, m sqlmock.Sqlmock) {
				mockExpect(t, m, querySysMetrics, dataVer2130XESysMetric)
				mockExpect(t, m, querySysStat, []byte("NAME|VALUE\nlogons current|bad"))
			},
			wantErr: "logons current",
		},
		"invalid wait": {
			prepare: func(t *testing.T, m sqlmock.Sqlmock) {
				mockExpect(t, m, querySysMetrics, nil)
				mockExpect(t, m, querySysStat, dataVer2130XESysStat)
				mockExpect(t, m, queryWaitClass, []byte("WAIT_CLASS|TIME_WAITED\nCommit|NaN"))
			},
			wantErr: "non-finite",
		},
		"invalid tablespace": {
			prepare: func(t *testing.T, m sqlmock.Sqlmock) {
				expectRows(t, m, dataVer2130XESysMetric, dataVer2130XESysStat, dataVer2130XEWaitClass,
					[]byte("TABLESPACE_NAME|ALLOCATED_BYTES|MAX_BYTES|USED_BYTES\nSPACE|10|10|bad"))
			},
			wantErr: `tablespace "SPACE": parse USED_BYTES`,
		},
		"late row error": {
			prepare: func(t *testing.T, m sqlmock.Sqlmock) {
				mockExpect(t, m, querySysMetrics, []byte("METRIC_NAME|VALUE\nSession Count|7"))
				mockExpect(t, m, querySysStat, nil)
				mockExpect(t, m, queryWaitClass, nil)
				rows, err := prepareMockRows(dataVer2130XETablespace)
				require.NoError(t, err)
				m.ExpectQuery(queryTablespace).WillReturnRows(rows.RowError(1, errors.New("read failed"))).RowsWillBeClosed()
			},
			wantErr: "read failed",
		},
		"empty poll": {
			prepare: func(t *testing.T, m sqlmock.Sqlmock) { expectRows(t, m, nil, nil, nil, nil) },
			wantErr: "no metrics",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			expectXE(t, m)
			require.NoError(t, collectCycle(c, t.Context()))
			before := readings(c)
			tt.prepare(t, m)
			require.ErrorContains(t, collectCycle(c, t.Context()), tt.wantErr)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Equal(t, uint64(1), meta.LastSuccessSeq)
			assert.Equal(t, before, readings(c, metrix.ReadRaw()))
			expectXE(t, m)
			require.NoError(t, collectCycle(c, t.Context()))
			assert.Equal(t, before, readings(c))
		})
	}
}

func TestCollector_SysMetricsContainer(t *testing.T) {
	for name, tt := range map[string]struct {
		version     string
		containerID string // empty: the container is not queried
		wantQuery   string
	}{
		"11g":                  {version: "11.2.0.4.0", wantQuery: querySysMetrics},
		"12.1 PDB":             {version: "12.1.0.2.0", wantQuery: querySysMetrics},
		"12.2 non-CDB":         {version: "12.2.0.1.0", containerID: "0", wantQuery: querySysMetrics},
		"19c CDB root":         {version: "19.0.0.0.0", containerID: "1", wantQuery: querySysMetrics},
		"12.2 PDB":             {version: "12.2.0.1.0", containerID: "3", wantQuery: queryConSysMetrics},
		"23ai PDB":             {version: "23.0.0.0.0", containerID: "3", wantQuery: queryConSysMetrics},
		"unrecognized version": {version: "unknown", wantQuery: querySysMetrics},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			c.sysMetricsQuery = ""
			mockExpect(t, m, queryVersion, []byte("VERSION\n"+tt.version))
			if tt.containerID != "" {
				mockExpect(t, m, queryContainerID, []byte("CON_ID\n"+tt.containerID))
			}
			mockExpect(t, m, tt.wantQuery, dataVer2130XESysMetric)
			mockExpect(t, m, querySysStat, dataVer2130XESysStat)
			mockExpect(t, m, queryWaitClass, dataVer2130XEWaitClass)
			mockExpect(t, m, queryTablespace, dataVer2130XETablespace)
			require.NoError(t, collectCycle(c, t.Context()))

			// The choice holds for the life of the job.
			mockExpect(t, m, tt.wantQuery, dataVer2130XESysMetric)
			mockExpect(t, m, querySysStat, dataVer2130XESysStat)
			mockExpect(t, m, queryWaitClass, dataVer2130XEWaitClass)
			mockExpect(t, m, queryTablespace, dataVer2130XETablespace)
			require.NoError(t, collectCycle(c, t.Context()))
		})
	}

	t.Run("failure retries", func(t *testing.T) {
		c, m := mockCollector(t)
		c.sysMetricsQuery = ""
		m.ExpectQuery(queryVersion).WillReturnError(errors.New("access denied"))
		require.ErrorContains(t, collectCycle(c, t.Context()), "read version: access denied")

		mockExpect(t, m, queryVersion, []byte("VERSION\n21.0.0.0.0"))
		mockExpect(t, m, queryContainerID, []byte("CON_ID\n3"))
		mockExpect(t, m, queryConSysMetrics, dataVer2130XESysMetric)
		mockExpect(t, m, querySysStat, dataVer2130XESysStat)
		mockExpect(t, m, queryWaitClass, dataVer2130XEWaitClass)
		mockExpect(t, m, queryTablespace, dataVer2130XETablespace)
		require.NoError(t, collectCycle(c, t.Context()))
	})
}

func TestCollector_Cancelled(t *testing.T) {
	c, _ := mockCollector(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, collectCycle(c, ctx), context.Canceled)
}

func mockCollector(t *testing.T) (*Collector, sqlmock.Sqlmock) {
	t.Helper()
	db, m, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	c := New()
	c.DSN = "oracle://test@localhost:1521/XE"
	c.db = db
	// TestCollector_SysMetricsContainer covers choosing the system metrics view.
	c.sysMetricsQuery = querySysMetrics
	t.Cleanup(func() {
		m.ExpectClose()
		c.Cleanup(t.Context())
		c.Cleanup(t.Context())
		assert.NoError(t, m.ExpectationsWereMet())
	})
	require.NoError(t, c.Init(t.Context()))
	return c, m
}

func collectCycle(c *Collector, ctx context.Context) error {
	managed, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cc := managed.CycleController()
	cc.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cc.AbortCycle()
		return err
	}
	return cc.CommitCycleSuccess()
}

func readings(c *Collector, opts ...metrix.ReadOption) map[string]float64 {
	got := make(map[string]float64)
	c.MetricStore().
		Read(append(opts, metrix.ReadFlatten())...).
		ForEachSeries(func(name string, labels metrix.LabelView, v float64) {
			if class, ok := labels.Get("wait_class"); ok {
				name += "/" + class
			}
			if space, ok := labels.Get("tablespace"); ok {
				name += "/" + space
			}
			got[name] = v
		})
	return got
}

func expectXE(t *testing.T, m sqlmock.Sqlmock) {
	t.Helper()
	expectRows(t, m, dataVer2130XESysMetric, dataVer2130XESysStat, dataVer2130XEWaitClass, dataVer2130XETablespace)
}

func expectRows(t *testing.T, m sqlmock.Sqlmock, metrics, stat, wait, spaces []byte) {
	t.Helper()
	mockExpect(t, m, querySysMetrics, metrics)
	mockExpect(t, m, querySysStat, stat)
	mockExpect(t, m, queryWaitClass, wait)
	mockExpect(t, m, queryTablespace, spaces)
}

func mockExpect(t *testing.T, mock sqlmock.Sqlmock, query string, rows []byte) {
	mockRows, err := prepareMockRows(rows)
	require.NoError(t, err)
	mock.ExpectQuery(query).WillReturnRows(mockRows).RowsWillBeClosed()
}

func prepareMockRows(data []byte) (*sqlmock.Rows, error) {
	if len(data) == 0 {
		return sqlmock.NewRows(nil), nil
	}

	r := bytes.NewReader(data)
	sc := bufio.NewScanner(r)

	var numColumns int
	var rows *sqlmock.Rows

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "-") {
			continue
		}

		parts := strings.Split(line, "|")
		for i, v := range parts {
			parts[i] = strings.TrimSpace(v)
		}

		if rows == nil {
			numColumns = len(parts)
			rows = sqlmock.NewRows(parts)
			continue
		}

		if len(parts) != numColumns {
			return nil, fmt.Errorf("prepareMockRows(): columns != values (%d/%d)", numColumns, len(parts))
		}

		values := make([]driver.Value, len(parts))
		for i, v := range parts {
			values[i] = v
		}
		rows.AddRow(values...)
	}

	if rows == nil {
		return nil, errors.New("prepareMockRows(): nil rows result")
	}

	return rows, sc.Err()
}
