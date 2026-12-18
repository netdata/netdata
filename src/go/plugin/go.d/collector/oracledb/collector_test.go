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
	c := creator.CreateV2()
	require.IsType(t, &Collector{}, c)
	// Keep the existing form timeout and retry interval distinct from file-based jobs.
	collecttest.AssertConfigSchemaDefaults(t, creator, c.Configuration().(Config), "timeout", "autodetection_retry")

	var ids []string
	for _, method := range creator.SharedFunctions() {
		ids = append(ids, method.ID)
		require.NotEmpty(t, method.Name)
		require.NotEmpty(t, method.RequiredParams)
		assert.Equal(t, "__sort", method.RequiredParams[0].ID)
		assert.NotEmpty(t, method.RequiredParams[0].Options)
	}
	assert.ElementsMatch(t, []string{"top-queries", "running-queries"}, ids)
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
		"sysmetric_blocks_corrupted":          0,
		"sysmetric_blocks_lost":               0,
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
		"wait_class_wait_time/Application":    0,
		"wait_class_wait_time/Commit":         0,
		"wait_class_wait_time/Concurrency":    0,
		"wait_class_wait_time/Configuration":  0,
		"wait_class_wait_time/Network":        0,
		"wait_class_wait_time/Other":          0,
		"wait_class_wait_time/Scheduler":      0,
		"wait_class_wait_time/System I/O":     4,
		"wait_class_wait_time/User I/O":       0,
	}, readings(c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestTablespaceUsage(t *testing.T) {
	c, m := mockCollector(t)
	spaces := []byte(`TABLESPACE_NAME|TABLESPACE_TYPE|AUTOEXTEND_STATUS|USED_BYTES|ALLOCATED_BYTES|MAX_BYTES
 FIXED|PERMANENT|NO|25|100|1000
 GROW|PERMANENT|YES|40|100|200
 MIX|UNDO|MIXED (1/2)|30|100|150
 OVER|PERMANENT|NO|110|100|100
 EMPTY|PERMANENT|YES|0|0|0
 TEMP|TEMPORARY|YES|40|100|200`)
	expectRows(t, m, nil, nil, nil, spaces)
	s, err := c.collect(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string]tablespace{
		"FIXED": {autoextend: "disabled", used: 25, available: 75, utilization: 25000},
		"GROW":  {autoextend: "enabled", used: 40, available: 160, utilization: 20000},
		"MIX":   {autoextend: "mixed", used: 30, available: 120, utilization: 20000},
		"OVER":  {autoextend: "disabled", used: 100, available: 0, utilization: 100000},
		"EMPTY": {autoextend: "enabled"},
	}, s.tablespaces)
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
				mockExpect(t, m, queryWaitClass, []byte("WAIT_CLASS|WAIT_TIME\nCommit|NaN"))
			},
			wantErr: "non-finite",
		},
		"invalid tablespace": {
			prepare: func(t *testing.T, m sqlmock.Sqlmock) {
				expectRows(t, m, dataVer2130XESysMetric, dataVer2130XESysStat, dataVer2130XEWaitClass,
					[]byte("TABLESPACE_NAME|ALLOCATED_BYTES|MAX_BYTES|USED_BYTES\nSPACE|10|10|bad"))
			},
			wantErr: "USED_BYTES",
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
	c.MetricStore().Read(append(opts, metrix.ReadFlatten())...).ForEachSeries(func(name string, labels metrix.LabelView, v float64) {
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
