// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ActiveSessions(t *testing.T) {
	type testCase struct {
		rows *sqlmock.Rows
		want map[string]float64
	}
	tests := map[string]testCase{
		"nothing runs": {
			rows: activeSessionRows(),
			want: map[string]float64{},
		},
		"one wait each": {
			rows: activeSessionRows().
				AddRow(51, true, "").
				AddRow(52, true, "SOS_SCHEDULER_YIELD").
				AddRow(53, true, "PAGEIOLATCH_SH").
				AddRow(54, true, "WRITELOG").
				AddRow(55, true, "HADR_SYNC_COMMIT").
				AddRow(56, true, "RESOURCE_SEMAPHORE_QUERY_COMPILE").
				AddRow(57, true, "MISCELLANEOUS"),
			want: map[string]float64{
				"cpu":         2,
				"buffer_io":   1,
				"tran_log_io": 1,
				"replication": 1,
				"other":       2,
			},
		},
		"idle sessions": {
			rows: activeSessionRows().
				AddRow(51, true, "WAITFOR").
				AddRow(52, true, "BROKER_RECEIVE_WAITFOR").
				AddRow(53, true, "SP_SERVER_DIAGNOSTICS_SLEEP").
				AddRow(54, true, "XE_LIVE_TARGET_TVF").
				AddRow(55, true, "TRACEWRITE").
				AddRow(56, true, "SLEEP_TASK"),
			want: map[string]float64{},
		},
		"idle exceptions leave active waits in the same categories": {
			rows: activeSessionRows().
				AddRow(51, true, "SQLTRACE_LOCK").
				AddRow(52, true, "SLEEP_BPOOL_STEAL").
				AddRow(53, true, "SLEEP_BUFFERPOOL_HELPLW"),
			want: map[string]float64{"other": 1, "memory": 2},
		},
		"parallel query with a running worker": {
			rows: activeSessionRows().
				AddRow(51, true, "CXPACKET").
				AddRow(51, false, "PAGEIOLATCH_SH").
				AddRow(51, false, ""),
			want: map[string]float64{
				"cpu": 1,
			},
		},
		"parallel query whose workers wait for a lock": {
			rows: activeSessionRows().
				AddRow(51, false, "LCK_M_S").
				AddRow(51, false, "CXCONSUMER").
				AddRow(51, true, "CXPACKET"),
			want: map[string]float64{
				"lock": 1,
			},
		},
		"parallel query whose workers wait for each other": {
			rows: activeSessionRows().
				AddRow(51, true, "CXPACKET").
				AddRow(51, false, "CXCONSUMER"),
			want: map[string]float64{
				"parallelism": 1,
			},
		},
		"session with two requests": {
			rows: activeSessionRows().
				AddRow(51, true, "WAITFOR").
				AddRow(51, true, "ASYNC_NETWORK_IO"),
			want: map[string]float64{
				"network_io": 1,
			},
		},
		"workers of a system session": {
			rows: activeSessionRows().AddRow(9, false, "LCK_M_X"),
			want: map[string]float64{},
		},
	}

	// Try each adjacent pair in both row orders. Multiple workers must count
	// as one session, even when most of them have a lower-priority wait.
	order := []struct{ wait, dimension string }{
		{"", "cpu"},
		{"LCK_M_S", "lock"},
		{"PAGEIOLATCH_SH", "buffer_io"},
		{"WRITELOG", "tran_log_io"},
		{"IO_COMPLETION", "other_disk_io"},
		{"ASYNC_NETWORK_IO", "network_io"},
		{"LATCH_EX", "latch"},
		{"PAGELATCH_EX", "buffer_latch"},
		{"RESOURCE_SEMAPHORE", "memory"},
		{"PREEMPTIVE_OS_FILEOPS", "preemptive"},
		{"HADR_SYNC_COMMIT", "replication"},
		{"UNRECOGNIZED_WAIT", "other"},
		{"CXCONSUMER", "parallelism"},
		{"WAITFOR", ""},
	}
	for i, higher := range order[:len(order)-1] {
		lower := order[i+1].wait
		tests["priority of "+higher.dimension] = testCase{
			rows: activeSessionRows().
				AddRow(51, true, lower).AddRow(51, false, lower).AddRow(51, false, higher.wait).
				AddRow(52, false, higher.wait).AddRow(52, false, lower).AddRow(52, true, lower),
			want: map[string]float64{higher.dimension: 2},
		}
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			m.ExpectQuery(queryActiveSessions).WillReturnRows(test.rows)
			require.NoError(t, runCycle(t, c, t.Context(), c.collectActiveSessions))

			got := make(map[string]float64)
			dimensions := 0
			c.MetricStore().
				Read(metrix.ReadFlatten()).
				ForEachSeries(func(metric string, _ metrix.LabelView, value float64) {
					dimensions++
					if value != 0 {
						got[strings.TrimPrefix(metric, "active_sessions_")] = value
					}
				})
			assert.Equal(t, test.want, got)
			assert.Equal(t, len(activities), dimensions, "every dimension has a value")
		})
	}
}

func TestCollector_OptionalFailureOmitsMeasurements(t *testing.T) {
	c, m := mockCollector(t)
	expectHadrEnabled(m, 0)
	expectRequired(m)
	m.ExpectQuery(queryActiveSessions).
		WillReturnRows(activeSessionRows().AddRow(51, true, "").RowError(0, errors.New("connection reset")))
	m.ExpectQuery(querySchedulers).WillReturnError(errors.New("permission denied"))
	m.ExpectQuery(queryTempdbSpace).WillReturnError(errors.New("permission denied"))
	expectBackupAccess(m, 0)
	expectJobInventory(m).WillReturnRows(jobRows())
	expectReplication(m)
	expectLocks(m)
	require.NoError(t, collectCycle(t, c, t.Context()))

	reader := c.MetricStore().Read()
	for _, name := range []string{"active_sessions", "worker_threads", "tasks_waiting", "tempdb_space"} {
		_, ok := reader.MeasureSet(name, nil)
		assert.False(t, ok, name)
	}
	_, hasCPU := reader.Value("cpu_user_ms", nil)
	assert.False(t, hasCPU)
	_, ok := reader.Value("user_connections", nil)
	assert.True(t, ok)
}

func TestCollector_OptionalChartsGapAfterFirstSample(t *testing.T) {
	c, m := mockCollector(t)
	expectHadrEnabled(m, 0)
	engine := collecttest.NewChartEngine(t, c)
	for i, available := range []bool{false, true, false, false, true} {
		expectRequired(m)
		if available {
			expectOptional(m)
		} else {
			for _, q := range []string{queryActiveSessions, querySchedulers, queryTempdbSpace, queryBackupAccess} {
				m.ExpectQuery(q).WillReturnError(errors.New("permission denied"))
			}
		}
		expectJobInventory(m).WillReturnRows(jobRows())
		expectReplication(m)
		expectLocks(m)
		plan := collecttest.CollectPlan(t, c, engine)
		for _, chart := range []string{"active_sessions", "tasks_waiting", "worker_threads", "worker_thread_utilization", "tempdb_space"} {
			seen := false
			for _, action := range plan.Actions {
				update, ok := action.(chartengine.UpdateChartAction)
				if !ok || !strings.Contains(update.ChartID, chart) {
					continue
				}
				seen = true
				require.NotEmpty(t, update.Values)
				if available && chart == "worker_thread_utilization" {
					require.Len(t, update.Values, 1)
					used := update.Values[0]
					assert.Equal(t, "used", used.Name)
					assert.True(t, used.IsFloat)
					assert.Equal(t, 100.0*95/576, used.Float64)
				}
				for _, v := range update.Values {
					assert.Equal(t, !available, v.IsEmpty, "sample %d, chart %s dimension %s", i, chart, v.Name)
				}
			}
			assert.Equal(t, i > 0, seen, "sample %d, chart %s", i, chart)
		}
	}
}

func TestCollector_WorkerUtilization(t *testing.T) {
	c, m := mockCollector(t)
	for _, sample := range []struct {
		active, limit int
		want          float64
	}{
		{240, 672, 100.0 * 240 / 672},
		{240, 256, 93.75},
		{480, 512, 93.75},
		{257, 256, 100.390625},
		{0, 256, 0},
	} {
		m.ExpectQuery(querySchedulers).WillReturnRows(schedulerRows().
			AddRow(100, 200, 1, 1, 2, sample.active, sample.limit, serverStart))
		require.NoError(t, runCycle(t, c, t.Context(), c.collectSchedulers))
		got, ok := c.MetricStore().
			Read(metrix.ReadFlatten()).
			Value("worker_threads_utilization", metrix.Labels{
				metrix.MeasureSetFieldLabel: "utilization",
			})
		require.True(t, ok)
		assert.Equal(t, sample.want, got)
	}
}

func TestCollector_CPUAcrossServerRuns(t *testing.T) {
	c, m := mockCollector(t)
	expectHadrEnabled(m, 0)
	engine := collecttest.NewChartEngine(t, c)
	restart := serverStart.Add(time.Hour)
	older := serverStart.Add(-time.Hour)
	var dimensions []string
	for i, sample := range []struct {
		started      time.Time
		user, kernel int64
		want         map[string]float64
	}{
		{serverStart, 2_000_000_000, 900, map[string]float64{"user": 0, "system": 0}},
		{serverStart, 6_000_000_000, 1100, map[string]float64{"user": 4_000_000_000, "system": 200}},
		{}, // A failed read must leave both baselines intact.
		{serverStart, 6_000_010_000, 1400, map[string]float64{"user": 4_000_010_000, "system": 500}},
		{restart, 10_000, 100, map[string]float64{"user": 0, "system": 0}},
		{restart, 12_000, 120, map[string]float64{"user": 2000, "system": 20}},
		{older, 910_000_000, 520_000, map[string]float64{"user": 0, "system": 0}},
		{older, 910_000_300, 520_010, map[string]float64{"user": 300, "system": 10}},
	} {
		// A reconnect can happen after the sessions query, which still reports serverStart.
		expectRequired(m)
		m.ExpectQuery(queryActiveSessions).WillReturnRows(activeSessionRows())
		if sample.started.IsZero() {
			m.ExpectQuery(querySchedulers).WillReturnError(errors.New("connection reset"))
		} else {
			m.ExpectQuery(querySchedulers).WillReturnRows(schedulerRows().
				AddRow(sample.user, sample.kernel, 1, 1, 2, 3, 4, sample.started))
		}
		expectTempdb(m)
		expectBackups(m, 0, backupRows())
		expectJobInventory(m).WillReturnRows(jobRows())
		expectReplication(m)
		expectLocks(m)

		var got map[string]float64
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			switch a := action.(type) {
			case chartengine.CreateDimensionAction:
				if a.ChartMeta.Context == "mssql.cpu_usage" {
					dimensions = append(dimensions, a.Name)
					assert.True(t, a.Float)
					assert.Equal(t, "incremental", string(a.Algorithm))
					assert.Equal(t, 10, a.Divisor)
				}
			case chartengine.UpdateChartAction:
				if a.ChartID == "mssql_cpu_usage" {
					got = make(map[string]float64)
					for _, v := range a.Values {
						assert.False(t, v.IsEmpty)
						assert.True(t, v.IsFloat)
						got[v.Name] = v.Float64
					}
				}
			}
		}
		assert.Equal(t, sample.want, got, "sample %d", i)
	}
	assert.ElementsMatch(t, []string{"user", "system"}, dimensions)
}

func TestCollector_SchedulersByVersion(t *testing.T) {
	c, m := mockCollector(t)
	for _, version := range []string{"10.0.6000", "10.50.6000", "10.00.1600", "16.0"} {
		c.refreshServerInfo(version, 3)
		cpu := version == "10.50.6000" || version == "16.0"
		rows := schedulerRows()
		if cpu {
			m.ExpectQuery(querySchedulers).WillReturnRows(rows.AddRow(2, 3, 4, 3, 5, 6, 8, serverStart))
		} else {
			m.ExpectQuery(querySchedulersWithoutCPU).WillReturnRows(rows.AddRow(nil, nil, 4, 3, 5, 6, 8, serverStart))
		}
		require.NoError(t, runCycle(t, c, t.Context(), c.collectSchedulers))
		reader := c.MetricStore().Read()
		for _, name := range []string{"cpu_user_ms", "cpu_system_ms"} {
			_, ok := reader.Value(name, nil)
			assert.Equal(t, cpu, ok, "%s on %s", name, version)
		}
		for name, want := range map[string][]float64{"tasks_waiting": {4, 5, 3}, "worker_threads": {6, 75}} {
			got, ok := reader.MeasureSet(name, nil)
			require.True(t, ok, name)
			assert.Equal(t, want, got.Values, name)
		}
	}
}

func TestCollector_OptionalQuerySamples(t *testing.T) {
	c, m := mockCollector(t)
	expectHadrEnabled(m, 0)
	engine := collecttest.NewChartEngine(t, c)
	for i, sec := range []int64{100, 110, 120, 130, 165, 175} {
		expectRequired(m)
		available := i == 1 || i == 5
		if available {
			expectOptional(m)
		} else {
			if i == 3 {
				m.ExpectQuery(queryActiveSessions).WillReturnRows(activeSessionRows())
			} else {
				m.ExpectQuery(queryActiveSessions).WillReturnError(errors.New("absent"))
			}
			for _, q := range []string{querySchedulers, queryTempdbSpace, queryBackupAccess} {
				m.ExpectQuery(q).WillReturnError(errors.New("absent"))
			}
		}
		expectJobInventory(m).WillReturnRows(jobRows())
		expectReplication(m)
		expectLocks(m)
		frames := chartSamples(t, collecttest.CollectPlan(t, c, engine), sec)
		require.NotEmpty(t, frames["user_connections"])
		require.Equal(t, available, frames["cpu_usage"] != "")
		switch {
		case i == 0:
			for _, id := range []string{"worker_threads", "worker_thread_utilization", "tasks_waiting", "active_sessions", "tempdb_space"} {
				require.NotContains(t, frames, id)
			}
		case available:
			require.Contains(t, frames["worker_threads"], "SET 'active' = 95\n")
		default:
			require.Equal(t, "SET 'active' = \n", frames["worker_threads"])
			require.Equal(t, "SET 'used' = \n", frames["worker_thread_utilization"])
			require.Equal(t, "SET 'cpu' = \nSET 'worker_thread' = \n", frames["tasks_waiting"])
			require.Equal(t, 5, strings.Count(frames["tempdb_space"], " = \n"))
			ending := " = \n"
			if i == 3 {
				ending = " = 0\n"
			}
			require.Equal(t, len(activities), strings.Count(frames["active_sessions"], ending))
		}
	}
}

func TestCollector_WorkerCountsAdmitUnavailableUtilization(t *testing.T) {
	c, m := mockCollector(t)
	e := collecttest.NewChartEngine(t, c)
	for i, limit := range []int{0, -1, 576} {
		if limit < 0 {
			m.ExpectQuery(querySchedulers).WillReturnError(errors.New("scheduler unavailable"))
		} else {
			m.ExpectQuery(querySchedulers).WillReturnRows(schedulerRows().AddRow(100, 200, 1, 1, 2, 95, limit, serverStart))
		}
		require.NoError(t, runCycle(t, c, t.Context(), func(ctx context.Context) error {
			c.metrics.instance.userConnections.Observe(5)
			err := c.collectSchedulers(ctx)
			if limit >= 0 {
				return err
			}
			require.Error(t, err)
			return nil
		}))
		plan, err := e.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		frames := chartSamples(t, plan.Plan(), 100+int64(i)*10)
		require.NoError(t, plan.Commit())
		if limit > 0 {
			require.Contains(t, frames["worker_thread_utilization"], "SET 'used' = 16")
		} else {
			require.Equal(t, "SET 'used' = \n", frames["worker_thread_utilization"])
		}
	}
}
