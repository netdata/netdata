// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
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
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Artifacts(t *testing.T) {
	creator, ok := collectorapi.DefaultRegistry.Lookup("rethinkdb")
	require.True(t, ok)
	c := creator.CreateV2().(*Collector)
	// The DynCfg form sets a retry interval. File jobs inherit the framework default.
	collecttest.AssertConfigSchemaDefaults(t, creator, c.Config, "autodetection_retry")
	template := c.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	metadata := readFile(t, "metadata.yaml")
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, map[string][]string{
		"server_stats_request_status": requestStates,
	})

	conn := &mockRethinkdbConn{
		rows: statsFixture(t),
	}
	c.newConn = func(Config) (rdbConn, error) { return conn, nil }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	handler := creator.MethodHandler(testJob{
		collector: c,
	})
	require.NotNil(t, handler)
	assert.Equal(t, 503, handler.Handle(t.Context(), "running-queries", nil).Status)
	require.NoError(t, c.Check(t.Context()))
	collecttest.AssertMetadataDocumentsFunctions(t, metadata, collecttest.MetadataFunctionsCheck{
		Module:        "rethinkdb",
		Methods:       creator.SharedFunctions(),
		Handler:       handler,
		JobSelectable: true,
	})
	c.Cleanup(t.Context())
	assert.Equal(t, 503, handler.Handle(t.Context(), "running-queries", nil).Status)
}

type testJob struct {
	collectorapi.RuntimeJob
	collector *Collector
}

func (j testJob) Collector() any { return j.collector }

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c = New()
	c.Address = ""
	assert.Error(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		connectErr error
		statsErr   error
		rows       [][]byte
	}{
		"connection failed":         {connectErr: errors.New("dial failed")},
		"cursor failed after a row": {rows: statsFixture(t), statsErr: errors.New("read failed")},
		"empty response":            {},
		"invalid JSON":              {rows: [][]byte{[]byte("{")}},
		"missing id":                {rows: [][]byte{[]byte("{}")}},
		"empty id":                  {rows: [][]byte{[]byte(`{"id":[]}`)}},
		"short server id":           {rows: [][]byte{[]byte(`{"id":["server"]}`)}},
		"blank server uuid":         {rows: [][]byte{[]byte(`{"id":["server",""]}`)}},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			conn := &mockRethinkdbConn{
				rows:     tc.rows,
				statsErr: tc.statsErr,
			}
			c.newConn = func(Config) (rdbConn, error) { return conn, tc.connectErr }
			require.NoError(t, c.Init(t.Context()))
			require.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
			if tc.connectErr != nil {
				assert.Zero(t, conn.closes)
			} else {
				assert.Equal(t, 1, conn.closes)
			}
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	conn := &mockRethinkdbConn{
		rows: statsFixture(t),
	}
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assert.Equal(t, 2, conn.calls)
	assert.Zero(t, conn.closes)

	// The fixture's cluster row reports one connection and no totals. Cluster
	// values must come from the two responding members, excluding the timeout.
	assert.Equal(t, map[string]map[string]float64{
		"": {
			"cluster_servers_stats_request_success": 2, "cluster_servers_stats_request_timeout": 1,
			"cluster_client_connections": 3, "cluster_clients_active": 3,
			"cluster_queries_total": 27, "cluster_read_docs_total": 3, "cluster_written_docs_total": 3,
		},
		"b7730db2-4303-4719-aef8-2a3c339c672b": {
			"success": 1, "timeout": 0, "client_connections": 1, "clients_active": 1,
			"queries_total": 13, "read_docs_total": 1, "written_docs_total": 1,
		},
		"f325e3c3-22d9-4005-b4b2-1f561d384edc": {
			"success": 1, "timeout": 0, "client_connections": 2, "clients_active": 2,
			"queries_total": 14, "read_docs_total": 2, "written_docs_total": 2,
		},
		"0f74c641-af5f-48d6-a005-35b8983c576a": {"success": 0, "timeout": 1},
	}, readings(c))
	for _, action := range plan.Actions {
		if d, ok := action.(chartengine.CreateDimensionAction); ok {
			isRate := strings.HasSuffix(d.ChartMeta.Units, "/s")
			assert.Equal(t, isRate, d.Algorithm == chartengine.AlgorithmIncremental, d.ChartID)
		}
	}
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 1, conn.closes)
}

func readings(c *Collector, opts ...metrix.ReadOption) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	reader := c.MetricStore().Read(append(opts, metrix.ReadFlatten())...)
	reader.ForEachSeries(func(name string, labels metrix.LabelView, v float64) {
		if math.IsNaN(v) {
			return
		}
		uuid, _ := labels.Get("server_uuid")
		if field, ok := labels.Get("measure_field"); ok {
			name = field
		} else if state, ok := labels.Get(name); ok {
			name = state
		}
		if out[uuid] == nil {
			out[uuid] = make(map[string]float64)
		}
		out[uuid][name] = v
	})
	return out
}

func TestCollector_AbortAndRecover(t *testing.T) {
	conn := &mockRethinkdbConn{
		rows: statsFixture(t),
	}
	c := newTestCollector(t, conn)
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	before := readings(c)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	// A parse error after staging the first server must not replace the snapshot.
	conn.rows = [][]byte{[]byte(`{"id":["server","new"],"server":"new"}`), []byte(`{"id":[]}`)}
	cycle.BeginCycle()
	require.Error(t, c.Collect(t.Context()))
	cycle.AbortCycle()
	assert.Equal(t, before, readings(c, metrix.ReadRaw()))
	assert.Empty(t, readings(c))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.Equal(t, 2, conn.calls)
	conn.rows = statsFixture(t)
	collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, before, readings(c))
}

func TestCollector_ServerLifecycle(t *testing.T) {
	cluster := []byte(`{"id":["cluster"]}`)
	online := []byte(`{"id":["server","a"],"server":"first","query_engine":{
		"client_connections":2,"clients_active":1,"queries_total":42,"read_docs_total":5,"written_docs_total":7
	}}`)
	timeout := []byte(`{"id":["server","a"],"error":"Timed out."}`)
	conn := &mockRethinkdbConn{
		rows: [][]byte{cluster, online},
	}
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	// A member found during Check may time out before the first scheduled poll.
	conn.rows = [][]byte{cluster, timeout}
	first := collecttest.CollectPlan(t, c, engine)
	var members []string
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && len(a.Labels) > 0 {
			assert.Equal(t, map[string]string{"server_uuid": "a", "server_name": "first"}, a.Labels)
			members = append(members, a.ChartID)
		}
	}
	require.NotEmpty(t, members)
	gaps := chartsWithGaps(first)
	require.NotEmpty(t, gaps)
	assert.Subset(t, members, gaps)
	assert.Equal(t, map[string]float64{"success": 0, "timeout": 1}, readings(c)["a"])
	for range 12 {
		plan := collecttest.CollectPlan(t, c, engine)
		assert.ElementsMatch(t, gaps, chartsWithGaps(plan))
		assert.Empty(t, removedChartIDs(plan))
	}
	conn.rows = [][]byte{cluster, online}
	recovered := collecttest.CollectPlan(t, c, engine)
	assert.Empty(t, chartsWithGaps(recovered))
	assert.Equal(t, map[string]float64{
		"success": 1, "timeout": 0, "client_connections": 2, "clients_active": 1,
		"queries_total": 42, "read_docs_total": 5, "written_docs_total": 7,
	}, readings(c)["a"])

	conn.rows = [][]byte{cluster, []byte(`{"id":["table","t"]}`)}
	removed := collecttest.CollectPlan(t, c, engine)
	assert.ElementsMatch(t, members, removedChartIDs(removed))
	remaining := readings(c)
	assert.NotContains(t, remaining, "a")
	require.NotEmpty(t, remaining[""])
	for _, v := range remaining[""] {
		assert.Zero(t, v)
	}

	conn.rows = [][]byte{cluster, bytes.Replace(online, []byte("first"), []byte("second"), 1)}
	returned := collecttest.CollectPlan(t, c, engine)
	var recreated []string
	for _, action := range returned.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			assert.Equal(t, "second", a.Labels["server_name"])
			recreated = append(recreated, a.ChartID)
		}
	}
	assert.ElementsMatch(t, members, recreated)
}

func chartsWithGaps(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok {
			for _, v := range a.Values {
				if v.IsEmpty {
					ids = append(ids, a.ChartID)
					break
				}
			}
		}
	}
	return ids
}

func removedChartIDs(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok {
			ids = append(ids, a.ChartID)
		}
	}
	return ids
}

func statsFixture(t testing.TB) [][]byte {
	return bytes.Split(bytes.TrimSpace(readFile(t, "testdata/v2.4.4/stats.txt")), []byte("\n"))
}

func newTestCollector(t *testing.T, conn *mockRethinkdbConn) *Collector {
	t.Helper()
	c := New()
	c.newConn = func(Config) (rdbConn, error) { return conn, nil }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

type mockRethinkdbConn struct {
	rows          [][]byte
	statsErr      error
	calls, closes int
}

func (m *mockRethinkdbConn) stats(ctx context.Context) ([][]byte, error) {
	m.calls++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.rows, m.statsErr
}

func (*mockRethinkdbConn) jobs(context.Context) ([]map[string]any, error) { return nil, nil }

func (m *mockRethinkdbConn) close() error { m.closes++; return nil }
