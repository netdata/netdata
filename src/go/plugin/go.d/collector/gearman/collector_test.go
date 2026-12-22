// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readFile(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
	// The form enables retries for new jobs. File jobs default to no retry.
	collecttest.AssertConfigSchemaDefaults(
		t,
		collectorapi.DefaultRegistry["gearman"],
		New().Config,
		"autodetection_retry",
	)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Address = ""
	assert.Error(t, c.Init(t.Context()))
}

func TestCollector_Collect(t *testing.T) {
	c, conn := testCollector(t)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assert.Equal(t, map[string]map[string]float64{
		"": {
			"jobs_running": 160, "jobs_waiting": 2,
			"priority_high": 22, "priority_normal": 26, "priority_low": 30,
		},
		"generic_worker1": {
			"function_jobs_running": 3, "function_jobs_waiting": 1, "function_workers_available": 500,
			"function_priority_high": 10, "function_priority_normal": 11, "function_priority_low": 12,
		},
		"generic_worker2": {
			"function_jobs_running": 78, "function_jobs_waiting": 0, "function_workers_available": 500,
			"function_priority_high": 4, "function_priority_normal": 5, "function_priority_low": 6,
		},
		"generic_worker3": {
			"function_jobs_running": 1, "function_jobs_waiting": 1, "function_workers_available": 760,
			"function_priority_high": 7, "function_priority_normal": 8, "function_priority_low": 9,
		},
		"prefix_generic_worker4": {
			"function_jobs_running": 78, "function_jobs_waiting": 0, "function_workers_available": 500,
			"function_priority_high": 1, "function_priority_normal": 2, "function_priority_low": 3,
		},
	}, samples(c))

	assert.Equal(t, 1, conn.connects)
	assert.Zero(t, conn.disconnects)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 1, conn.disconnects)
}

func TestCollector_Empty(t *testing.T) {
	c, conn := testCollector(t)
	conn.status = []byte("old_task\n.\n")
	conn.priority = []byte(".")
	require.NoError(t, c.Check(t.Context()))
	require.NoError(t, collect(t.Context(), c))
	assert.Equal(t, map[string]map[string]float64{
		"": {
			"jobs_running": 0, "jobs_waiting": 0,
			"priority_high": 0, "priority_normal": 0, "priority_low": 0,
		},
	}, samples(c))
}

func TestCollector_WhitespaceOnlyName(t *testing.T) {
	c, conn := testCollector(t)
	conn.status = []byte("  \t4\t3\t1\n_\t10\t5\t2\n.\n")
	conn.priority = []byte("_\t0\t2\t3\t2\n  \t0\t1\t2\t1\n.\n")
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	got := samples(c)
	assert.Equal(t, float64(8), got[""]["jobs_running"])
	assert.Equal(t, float64(3), got["_"]["function_jobs_running"])
	assert.Equal(t, float64(1), got["_"]["function_priority_normal"])
}

func TestCollector_FailedPoll(t *testing.T) {
	failure := errors.New("unavailable")
	for name, tc := range map[string]struct {
		fail        func(*mockConn)
		wantErr     string
		disconnects int
	}{
		"connect": {
			fail:    func(m *mockConn) { m.connectErr = failure },
			wantErr: "connect",
		},
		"status query": {
			fail:        func(m *mockConn) { m.statusErr = failure },
			wantErr:     "query status",
			disconnects: 1,
		},
		"priority query": {
			fail:        func(m *mockConn) { m.priorityErr = failure },
			wantErr:     "query prioritystatus",
			disconnects: 1,
		},
		"missing status terminator": {
			fail:    func(m *mockConn) { m.status = []byte("new 4 2 1\n") },
			wantErr: "parse status",
		},
		"bad status count": {
			fail:    func(m *mockConn) { m.status = []byte("new 4 2 invalid\n.\n") },
			wantErr: "available count",
		},
		"missing priority terminator": {
			fail:    func(m *mockConn) { m.priority = nil },
			wantErr: "parse prioritystatus",
		},
		"bad priority count": {
			fail:    func(m *mockConn) { m.priority = []byte("new 7 invalid 3 1\n.\n") },
			wantErr: "normal count",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, conn := testCollector(t)
			tc.fail(conn)
			require.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
			assert.Equal(t, tc.disconnects, conn.disconnects)
			c.Cleanup(t.Context())

			c, conn = testCollector(t)
			require.NoError(t, collect(t.Context(), c))
			before := samples(c)
			c.Cleanup(t.Context())
			conn.status = []byte("new 4 2 1\n.\n")
			tc.fail(conn)
			require.ErrorContains(t, collect(t.Context(), c), tc.wantErr)
			assert.Equal(t, 1+tc.disconnects, conn.disconnects)
			assert.Empty(t, samples(c))
			assert.Equal(t, before, samples(c, metrix.ReadRaw()))
			assert.Equal(t, uint64(1), c.MetricStore().Read().CollectMeta().LastSuccessSeq)

			conn.connectErr, conn.statusErr, conn.priorityErr = nil, nil, nil
			conn.status, conn.priority = []byte("."), []byte(".")
			require.NoError(t, collect(t.Context(), c))
			assert.Zero(t, samples(c)[""]["jobs_running"])
			assert.NotContains(t, samples(c), "generic_worker1")
		})
	}
}

func TestCollector_Cancelled(t *testing.T) {
	c, conn := testCollector(t)
	ctx, cancel := context.WithCancel(t.Context())
	conn.onStatus = cancel
	require.ErrorIs(t, collect(ctx, c), context.Canceled)
	assert.Zero(t, conn.priorityQueries)
	assert.Empty(t, samples(c))
}

func testCollector(t *testing.T) (*Collector, *mockConn) {
	t.Helper()
	c := New()
	conn := &mockConn{
		status:   readFile(t, "testdata/status.txt"),
		priority: readFile(t, "testdata/priority-status.txt"),
	}
	c.newConn = func(Config) gearmanConn { return conn }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, conn
}

func collect(ctx context.Context, c *Collector) error {
	store, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func samples(c *Collector, opts ...metrix.ReadOption) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	c.MetricStore().
		Read(append(opts, metrix.ReadFlatten())...).
		ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
			fn, _ := labels.Get("function_name")
			if out[fn] == nil {
				out[fn] = make(map[string]float64)
			}
			out[fn][name] = value
		})
	return out
}

type mockConn struct {
	status, priority                       []byte
	connectErr, statusErr, priorityErr     error
	connects, disconnects, priorityQueries int
	onStatus                               func()
}

func (m *mockConn) connect() error {
	m.connects++
	return m.connectErr
}

func (m *mockConn) disconnect() {
	m.disconnects++
}

func (m *mockConn) queryStatus() ([]byte, error) {
	if m.onStatus != nil {
		m.onStatus()
	}
	return m.status, m.statusErr
}

func (m *mockConn) queryPriorityStatus() ([]byte, error) {
	m.priorityQueries++
	return m.priority, m.priorityErr
}
