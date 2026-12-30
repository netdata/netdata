// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_SessionActivity(t *testing.T) {
	type testCase struct {
		rows *sessionActivity
		want map[string]float64
	}
	tests := map[string]testCase{
		"nothing runs": {
			rows: sessionActivityRows(),
			want: map[string]float64{},
		},
		"one wait each": {
			rows: sessionActivityRows().
				request(51, "").
				request(52, "SOS_SCHEDULER_YIELD").
				request(53, "PAGEIOLATCH_SH").
				request(54, "WRITELOG").
				request(55, "HADR_SYNC_COMMIT").
				request(56, "RESOURCE_SEMAPHORE_QUERY_COMPILE").
				request(57, "MISCELLANEOUS"),
			want: map[string]float64{
				"cpu":         2,
				"buffer_io":   1,
				"tran_log_io": 1,
				"replication": 1,
				"other":       2,
			},
		},
		"idle sessions": {
			rows: sessionActivityRows().
				request(51, "WAITFOR").
				request(52, "BROKER_RECEIVE_WAITFOR").
				request(53, "SP_SERVER_DIAGNOSTICS_SLEEP").
				request(54, "XE_LIVE_TARGET_TVF").
				request(55, "TRACEWRITE").
				request(56, "SLEEP_TASK"),
			want: map[string]float64{},
		},
		"idle exceptions leave active waits in the same categories": {
			rows: sessionActivityRows().
				request(51, "SQLTRACE_LOCK").
				request(52, "SLEEP_BPOOL_STEAL").
				request(53, "SLEEP_BUFFERPOOL_HELPLW"),
			want: map[string]float64{"other": 1, "memory": 2},
		},
		"parallel query with a running worker": {
			rows: sessionActivityRows().
				request(51, "CXPACKET").
				worker(51, 0, "PAGEIOLATCH_SH").
				worker(51, 0, ""),
			want: map[string]float64{
				"cpu": 1,
			},
		},
		"parallel query whose workers wait for a lock": {
			rows: sessionActivityRows().
				worker(51, 0, "LCK_M_S").
				worker(51, 0, "CXCONSUMER").
				request(51, "CXPACKET"),
			want: map[string]float64{
				"lock": 1,
			},
		},
		"parallel query whose workers wait for each other": {
			rows: sessionActivityRows().
				request(51, "CXPACKET").
				worker(51, 0, "CXCONSUMER"),
			want: map[string]float64{
				"parallelism": 1,
			},
		},
		"session with two requests": {
			rows: sessionActivityRows().
				request(51, "WAITFOR").
				request(51, "ASYNC_NETWORK_IO"),
			want: map[string]float64{
				"network_io": 1,
			},
		},
		"workers of a system session": {
			rows: sessionActivityRows().request(9, "CXPACKET").worker(9, 0, "LCK_M_X"),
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
			rows: sessionActivityRows().
				request(51, lower).worker(51, 0, lower).worker(51, 0, higher.wait).
				worker(52, 0, higher.wait).worker(52, 0, lower).request(52, lower),
			want: map[string]float64{higher.dimension: 2},
		}
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			expectSessionActivity(m, test.rows)
			require.NoError(t, runParts(t, c, "session activity"))

			got := make(map[string]float64)
			dimensions := 0
			c.MetricStore().
				Read(metrix.ReadFlatten()).
				ForEachSeries(func(metric string, _ metrix.LabelView, value float64) {
					dimension, ok := strings.CutPrefix(metric, "active_sessions_")
					if !ok {
						return
					}
					dimensions++
					if value != 0 {
						got[dimension] = value
					}
				})
			assert.Equal(t, test.want, got)
			assert.Equal(t, len(activityDimensions), dimensions, "every dimension has a value")
		})
	}
}

func TestCollector_BlockedSessions(t *testing.T) {
	type want struct{ blocked, longest float64 }
	switched := sessionActivityRows().request(51, "CXPACKET").worker(51, 100, "CXCONSUMER")
	switched.workers.AddRow([]byte{1, 1}, []byte{2, 99}, 5000, "LCK_M_S") // the worker has another task meanwhile
	tests := map[string]struct {
		rows *sessionActivity
		want want
	}{
		"nothing runs": {rows: sessionActivityRows()},
		"no blocker": {
			rows: sessionActivityRows().
				blocked(51, 0, 5000, "ASYNC_NETWORK_IO").
				blocked(52, -5, 6000, "PAGEIOLATCH_SH"). // a latch without a known owner
				blocked(53, 53, 7000, "CXPACKET"),       // its own workers
		},
		"blockers without a session": {
			rows: sessionActivityRows().
				blocked(51, -2, 1000, "LCK_M_S").
				blocked(52, -3, 3000, "LCK_M_S").
				blocked(53, -4, 2000, "PAGELATCH_EX"),
			want: want{blocked: 3, longest: 3},
		},
		"system session": {
			rows: sessionActivityRows().blocked(9, 51, 1500, "LCK_M_SCH_M"),
			want: want{blocked: 1, longest: 1.5},
		},
		"two requests of a session": {
			rows: sessionActivityRows().blocked(51, 60, 1000, "LCK_M_S").blocked(51, 61, 2000, "LCK_M_S"),
			want: want{blocked: 1, longest: 2},
		},
		"workers of parallel queries": {
			rows: sessionActivityRows().
				request(51, "CXPACKET").
				worker(51, 4000, "LCK_M_S").worker(51, 5000, "LCK_M_IS").worker(51, 9000, "CXCONSUMER").
				request(52, "CXPACKET").worker(52, 9000, "PAGEIOLATCH_SH").worker(52, 9000, "").
				blocked(53, 51, 3000, "LCK_M_S"),
			want: want{blocked: 2, longest: 5},
		},
		"worker with another task": {rows: switched},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			expectSessionActivity(m, test.rows)
			require.NoError(t, runParts(t, c, "session activity"))

			reader := c.MetricStore().Read()
			blocked, ok := reader.MeasureSet("blocked", nil)
			require.True(t, ok)
			longest, ok := reader.MeasureSet("longest_block", nil)
			require.True(t, ok)
			assert.Equal(t, test.want, want{blocked: blocked.Values[0], longest: longest.Values[0]})
		})
	}
}

func TestCollector_OldestTransaction(t *testing.T) {
	c, m := mockCollector(t)
	// Without an open transaction of a session the batch does not read the ages.
	m.ExpectQuery(mssqlfunc.QueryOldestTransaction).WillReturnRows(
		sqlmock.NewRows([]string{"session"}).AddRow(9), sqlmock.NewRows([]string{"session", "transaction"}))
	require.NoError(t, runParts(t, c, "oldest transaction"))
	age, ok := c.MetricStore().Read().MeasureSet("oldest_transaction", nil)
	require.True(t, ok)
	assert.Equal(t, []float64{0}, age.Values)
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
		require.NoError(t, runParts(t, c, "schedulers"))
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
		expectSessionActivity(m, sessionActivityRows())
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
		require.NoError(t, runParts(t, c, "schedulers"))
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
	engine := collecttest.NewChartEngine(t, c)
	for i, sec := range []int64{100, 110, 120, 130, 165, 175} {
		expectRequired(m)
		available := i == 1 || i == 5
		if available {
			expectOptional(m)
		} else {
			if i == 3 {
				expectSessionActivity(m, sessionActivityRows())
			} else {
				m.ExpectQuery(mssqlfunc.QuerySessionActivity).WillReturnError(errors.New("absent"))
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
			require.Equal(t, len(activityDimensions), strings.Count(frames["active_sessions"], ending))
		}
	}
}

func TestCollector_WorkerCountsAdmitUnavailableUtilization(t *testing.T) {
	c, m := mockCollector(t)
	onlyParts(t, c, "schedulers")
	e := collecttest.NewChartEngine(t, c)
	for i, limit := range []int{0, -1, 576} {
		if limit < 0 {
			m.ExpectQuery(querySchedulers).WillReturnError(errors.New("scheduler unavailable"))
		} else {
			m.ExpectQuery(querySchedulers).WillReturnRows(schedulerRows().AddRow(100, 200, 1, 1, 2, 95, limit, serverStart))
		}
		expectSessions(m, standalone)
		require.NoError(t, collectCycle(t, c, t.Context()))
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
