// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		prepare func(*Collector)
		wantErr string
	}{
		"defaults":       {},
		"missing URL":    {prepare: func(c *Collector) { c.URL = "" }, wantErr: "check configuration: 'url' not set"},
		"URL no scheme":  {prepare: func(c *Collector) { c.URL = "127.0.0.1:15672" }, wantErr: "check configuration"},
		"invalid TLS CA": {prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" }, wantErr: "init HTTP client"},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.prepare != nil {
				test.prepare(c)
			}
			err := c.Init(t.Context())
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, c.MetricStore())
			}
			c.Cleanup(t.Context())
		})
	}
}

// An Init error is not retried, so a token file that appears after Netdata starts must fail Check instead.
func TestCollector_MissingBearerTokenFile(t *testing.T) {
	c := New()
	c.BearerTokenFile = filepath.Join(t.TempDir(), "token")

	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	assert.ErrorContains(t, c.Check(t.Context()), "bearer token file")
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	for name, test := range map[string]struct {
		path    string
		status  int
		body    string
		wantErr string
	}{
		"not RabbitMQ":   {path: "/api/whoami", body: `{"other":true}`, wantErr: "'/api/whoami' returned no user name"},
		"malformed tags": {path: "/api/whoami", body: `{"name":"reader","tags":42}`},
		"invalid JSON":   {path: "/api/whoami", body: "invalid"},
		"not found":      {path: "/api/whoami", status: http.StatusNotFound, wantErr: "returned HTTP status code: 404"},
		"error body": {
			path:    "/api/nodes",
			status:  http.StatusUnauthorized,
			body:    `{"error":"not_authorised","reason":"Not monitor user"}`,
			wantErr: "returned HTTP status code: 401 (error 'not_authorised', reason 'Not monitor user')",
		},
		"cluster ID":     {path: urlPathClusterID, status: http.StatusServiceUnavailable},
		"overview":       {path: "/api/overview", status: http.StatusNotFound},
		"nodes":          {path: "/api/nodes", status: http.StatusNotFound},
		"vhosts":         {path: "/api/vhosts", status: http.StatusNotFound},
		"enabled queues": {path: "/api/queues", status: http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			c := testCollector(t, true, func(w http.ResponseWriter, path string) bool {
				if path != test.path {
					return false
				}
				if test.status != 0 {
					w.WriteHeader(test.status)
				}
				_, _ = io.WriteString(w, test.body)
				return true
			})
			err := c.Check(t.Context())
			require.Error(t, err)
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_ClusterMetadata(t *testing.T) {
	for name, test := range map[string]struct {
		tags          string
		clusterIDBody string // empty: 404
		overview      string // empty: the fixture, whose cluster name is "rabbit@pve-deb-work"
		clusterID     string
		clusterName   string
	}{
		"non-administrator": {tags: `["monitoring"]`, clusterName: "rabbit@pve-deb-work"},
		"administrator": {
			tags:          `["administrator"]`,
			clusterIDBody: `{"value":"rabbitmq-cluster-id-c1","name":"internal_cluster_id"}`,
			overview:      `{"cluster_name":"east"}`,
			clusterID:     "c1",
			clusterName:   "east",
		},
		"legacy tag string": {
			tags:          `"management,administrator"`,
			clusterIDBody: `{"value":"rabbitmq-cluster-id-c1","name":"internal_cluster_id"}`,
			clusterID:     "c1",
			clusterName:   "rabbit@pve-deb-work",
		},
		"missing ID parameter": {tags: `["administrator"]`, clusterID: "unknown", clusterName: "rabbit@pve-deb-work"},
	} {
		t.Run(name, func(t *testing.T) {
			var whoami, clusterID, overview atomic.Int32
			c := testCollector(t, false, func(w http.ResponseWriter, path string) bool {
				switch path {
				case "/api/whoami":
					whoami.Add(1)
					_, _ = fmt.Fprintf(w, `{"name":"reader","tags":%s}`, test.tags)
				case urlPathClusterID:
					clusterID.Add(1)
					if test.clusterIDBody == "" {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `{"error":"not_found","reason":"Not Found"}`)
					} else {
						_, _ = io.WriteString(w, test.clusterIDBody)
					}
				case "/api/overview":
					// The first overview fails: the user and the cluster ID are still read only once. From the third on,
					// the name changes: the labels keep the name of the first successful overview.
					switch n := overview.Add(1); {
					case n == 1:
						w.WriteHeader(http.StatusServiceUnavailable)
						return true
					case n > 2:
						_, _ = io.WriteString(w, `{"cluster_name":"west"}`)
						return true
					}
					if test.overview == "" {
						return false
					}
					_, _ = io.WriteString(w, test.overview)
				case "/api/queues":
					t.Error("queue request with queue collection disabled")
				default:
					return false
				}
				return true
			})
			require.ErrorContains(t, c.Check(t.Context()), "/api/overview")
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			engine := collecttest.NewChartEngine(t, c)
			first := collecttest.CollectPlan(t, c, engine)
			labels := chartLabels(first)
			require.NotEmpty(t, labels)
			for _, l := range labels {
				assert.Contains(t, l, "cluster_id")
				assert.Contains(t, l, "cluster_name")
				assert.Equal(t, test.clusterID, l["cluster_id"])
				assert.Equal(t, test.clusterName, l["cluster_name"])
				assert.NotContains(t, l, "queue")
				assert.NotContains(t, l, "measure_field")
			}
			collecttest.CollectPlan(t, c, engine)
			assert.EqualValues(t, 1, whoami.Load())
			if isAdministrator([]string{test.tags}) {
				assert.EqualValues(t, 1, clusterID.Load())
			} else {
				assert.Zero(t, clusterID.Load())
			}
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c := testCollector(t, true, nil)
	require.NoError(t, c.Check(t.Context()))
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assert.Zero(t, gaps(plan))
	values := readings(c)
	for key, want := range map[string][]float64{
		"overview_exchanges":       {14},
		"overview_queues":          {4},
		"messages_get":             {3},
		"messages_get_empty":       {2},
		"messages_deliver_get":     {4},
		"churn_queue_declared":     {3},
		"churn_connection_closed":  {8},
		"churn_connection_created": {7},
		"node_memory":              {142905344, 160018432},
		"node_disk_free":           {46901432320, 103827365888},
		"node_uptime":              {73793, 241932},
		"node_fds":                 {42, 48},
		"node_procs":               {438, 467},
		"peer_received":            {2297460158, 2374358706},
		"peer_sent":                {2297379728, 2374459095},
		"vhost_get":                {0, 3},
		"vhost_confirm":            {0, 1},
		"queue_get":                {0, 0, 0, 3},
		"queue_running":            {1, 1, 1, 1},
	} {
		assert.Equal(t, want, values[key], key)
	}
	for _, labels := range chartLabels(plan) {
		if _, ok := labels["queue"]; ok {
			assert.Equal(t, "classic", labels["type"])
			assert.NotEmpty(t, labels["vhost"])
			assert.NotEmpty(t, labels["node"])
		}
	}
}

func TestCollector_States(t *testing.T) {
	c := testCollector(t, true, func(w http.ResponseWriter, path string) bool {
		switch path {
		case "/api/nodes":
			_, _ = io.WriteString(
				w,
				`[{"name":"n","os_pid":"1","running":true,"partitions":["peer"],"mem_alarm":true,"disk_free_alarm":true}]`,
			)
		case "/api/vhosts":
			_, _ = io.WriteString(
				w,
				`[{"name":"a","cluster_state":{"n":"running","p":"nodedown"}},{"name":"b","cluster_state":{"n":"stopped"}}]`,
			)
		case "/api/queues":
			_, _ = io.WriteString(
				w,
				`[{"name":"idle","state":"running","idle_since":"now"},{"name":"unknown","state":"unknown"},
				{"name":"a","state":"minority"},{"name":"b","state":"stopped"},{"name":"c","state":"crashed"},
				{"name":"d","state":"down"},{"name":"e","state":"terminated"}]`,
			)
		default:
			return false
		}
		return true
	})
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	values := readings(c)
	for k, want := range map[string][]float64{
		"node_partition_detected": {1},
		"node_partition_clear":    {0},
		"node_mem_triggered":      {1},
		"node_disk_triggered":     {1},
		"vhost_running":           {0, 0},
		"vhost_stopped":           {0, 1},
		"vhost_partial":           {0, 1},
		"queue_running":           {0, 0, 0, 0, 0, 0, 0},
	} {
		assert.Equal(t, want, values[k], k)
	}
	for _, state := range []string{"idle", "crashed", "stopped", "minority", "terminated", "down"} {
		assert.Equal(t, []float64{0, 0, 0, 0, 0, 0, 1}, values["queue_"+state], state)
	}
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func testCollector(t *testing.T, queues bool, override func(http.ResponseWriter, string) bool) *Collector {
	t.Helper()
	fixtures := make(map[string][]byte)
	for _, name := range []string{"whoami", "overview", "nodes", "vhosts", "queues"} {
		fixtures["/api/"+name] = readFile(t, "testdata/v4.0.3/cluster/"+name+".json")
	}
	// The cluster ID of the v4.0.3 fixtures, in the form /api/global-parameters answers it.
	fixtures[urlPathClusterID] = []byte(
		`{"value":"rabbitmq-cluster-id-k4mxA-XhKLAErEaNk_o8_Q","name":"internal_cluster_id"}`,
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if override != nil && override(w, r.URL.Path) {
			return
		}
		if data, ok := fixtures[r.URL.Path]; ok {
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL
	c.CollectQueues = queues
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func readings(c *Collector, opts ...metrix.ReadOption) map[string][]float64 {
	out := make(map[string][]float64)
	c.MetricStore().
		Read(append(opts, metrix.ReadFlatten())...).
		ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
			out[name] = append(out[name], value)
		})
	for _, values := range out {
		slices.Sort(values)
	}
	return out
}

func chartLabels(plan chartengine.Plan) map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			out[create.ChartID] = create.Labels
		}
	}
	return out
}

func gaps(plan chartengine.Plan) int {
	count := 0
	for _, a := range plan.Actions {
		if update, ok := a.(chartengine.UpdateChartAction); ok {
			for _, v := range update.Values {
				if v.IsEmpty {
					count++
				}
			}
		}
	}
	return count
}
