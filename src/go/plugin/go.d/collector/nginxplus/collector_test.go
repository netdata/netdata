// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	jsonConfig := readFile(t, "testdata/config.json")
	yamlConfig := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, New(), jsonConfig, yamlConfig)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	c.URL = ""
	require.Error(t, c.Init(t.Context()))
	c.Cleanup(t.Context())

	c = New()
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_ChartTemplate(t *testing.T) {
	c := New()
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), c.ChartTemplateYAML(), nil)
}

func TestMetadataDocumentsChartLabels(t *testing.T) {
	var metadata struct {
		Modules []struct {
			Metrics struct {
				Scopes []struct {
					Labels  []struct{ Name string }
					Metrics []struct{ Name string }
				}
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(readFile(t, "metadata.yaml"), &metadata))
	require.Len(t, metadata.Modules, 1)
	documented := make(map[string][]string)
	for _, scope := range metadata.Modules[0].Metrics.Scopes {
		var keys []string
		for _, label := range scope.Labels {
			keys = append(keys, label.Name)
		}
		slices.Sort(keys)
		for _, metric := range scope.Metrics {
			documented[metric.Name] = keys
		}
	}

	c, _ := newTestCollector(t)
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	observed := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			keys := slices.Sorted(maps.Keys(a.Labels))
			assert.Equal(t, documented[a.Meta.Context], keys, a.ChartID)
			observed[a.Meta.Context] = keys
		}
	}
	assert.Equal(t, documented, observed)
}

func TestCollector_Check(t *testing.T) {
	for name, updates := range map[string]map[string]string{
		"invalid data":          {"/api/": "not JSON"},
		"no versions":           {"/api/": "[]"},
		"discovery failure":     {"/api/8/http": ""},
		"unsupported endpoints": {"/api/8": `["slabs"]`},
		"all requests failed":   {"/api/8": `["nginx","connections"]`, "/api/8/nginx": "", "/api/8/connections": "bad JSON"},
		"empty inventory only":  {"/api/8": `["resolvers"]`, "/api/8/resolvers": "{}"},
		"connection refused":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			// A failed Check does not start a job. Exercise direct collection
			// independently, without a previous probe's discovery state.
			prepare := func() *Collector {
				c, api := newTestCollector(t)
				if updates == nil {
					api.server.Close()
				}
				for path, body := range updates {
					api.set(path, body)
				}
				return c
			}
			require.Error(t, prepare().Check(t.Context()))
			c := prepare()
			require.Error(t, failedCycle(t, c, t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c, api := newTestCollector(t)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assert.Equal(t, 1, api.calls("/api/"))
	assert.Equal(t, 1, api.calls("/api/8"))
	assert.Equal(t, 2, api.calls("/api/8/stream/upstreams"))

	got := readings(c)
	for key, want := range map[string][]float64{
		"nginx_uptime":                         {18},
		"connections_accepted":                 {6079},
		"connections_active":                   {1},
		"connections_idle":                     {8},
		"ssl_handshakes":                       {15804607},
		"ssl_handshakes_failed":                {37862},
		"ssl_session_reuses":                   {13096060},
		"ssl_no_common_protocol":               {16648},
		"ssl_no_common_cipher":                 {24},
		"ssl_handshake_timeout":                {4},
		"http_requests_total":                  {8363},
		"http_requests_current":                {1},
		"http_server_zone_requests_processing": {1},
		"http_server_zone_requests":            {8962},
		"http_server_zone_responses_2xx":       {8960},
		"http_server_zone_responses_4xx":       {1},
		"http_server_zone_bytes_received":      {1773834},
		"http_server_zone_bytes_sent":          {4585734},
		"http_location_zone_requests":          {0, 9188},
		"http_location_zone_bytes_sent":        {0, 4668778},
		"http_location_zone_responses_2xx":     {0, 9187},
		"http_upstream_peers":                  {2},
		"http_upstream_server_requests":        {26, 102},
		"http_upstream_server_responses_2xx":   {0, 102},
		"http_upstream_server_response_time":   {0, 1},
		"http_upstream_server_header_time":     {0, 1},
		"http_upstream_server_downtime":        {0, 1020},
		"http_upstream_server_bytes_sent":      {0, 9180},
		"http_upstream_server_state_unavail":   {0, 1},
		"http_cache_state_warm":                {1},
		"http_cache_bypassed_responses":        {109},
		"http_cache_bypassed_bytes":            {67035},
		"stream_server_zone_connections":       {0},
		"stream_upstream_peers":                {2},
		"stream_upstream_server_state_up":      {1, 1},
		"resolver_zone_requests_name":          {0, 638797},
		"resolver_zone_requests_srv":           {0, 2939408},
		"resolver_zone_responses_nxdomain":     {40022, 2939404},
		"resolver_zone_responses_timedout":     {0, 4},
	} {
		assert.Equal(t, want, got[key], key)
	}

	var streamGroup bool
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			if a.Labels["stream_upstream_name"] == "stream_backend" && a.Labels["stream_upstream_server_address"] == "" {
				streamGroup = true
				assert.Equal(t, map[string]string{
					"stream_upstream_name": "stream_backend",
					"stream_upstream_zone": "tcp_servers",
				}, a.Labels)
			}
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				assert.False(t, v.IsEmpty, "%s/%s", a.ChartID, v.Name)
			}
		}
	}
	assert.True(t, streamGroup)
}

func TestCollector_PartialResponses(t *testing.T) {
	for name, tt := range map[string]struct {
		updates map[string]string
		want    map[string][]float64
		missing string
		gap     string
	}{
		"only nginx and resolvers": {
			updates: map[string]string{"/api/8": `["nginx","resolvers"]`},
			want:    map[string][]float64{"nginx_uptime": {18}, "resolver_zone_requests_srv": {0, 2939408}},
			gap:     "connections_active",
		},
		"no stream data": {
			updates: map[string]string{"/api/8/stream/server_zones": "", "/api/8/stream/upstreams": ""},
			want:    map[string][]float64{"http_requests_total": {8363}, "http_upstream_peers": {2}},
			missing: "stream_upstream_peers",
		},
		"partially decoded map": {
			updates: map[string]string{"/api/8/http/caches": `{"first":{"size":9},"bad":{"size":"invalid"}}`},
			want:    map[string][]float64{"connections_idle": {8}},
			missing: "http_cache_size",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, api := newTestCollector(t)
			for path, body := range tt.updates {
				api.set(path, body)
			}
			require.NoError(t, c.Check(t.Context()))
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			got := readings(c)
			for key, want := range tt.want {
				assert.Equal(t, want, got[key], key)
			}
			if tt.gap != "" {
				require.Len(t, got[tt.gap], 1)
				assert.True(t, math.IsNaN(got[tt.gap][0]))
			}
			if tt.missing != "" {
				assert.NotContains(t, got, tt.missing)
			}
			for path, body := range tt.updates {
				if body == "" {
					assert.Equal(t, 1, api.calls(path), "404 suppresses requests until rediscovery")
				}
			}
		})
	}
}

func TestCollector_CacheTotals(t *testing.T) {
	c, api := newTestCollector(t)
	api.set("/api/8/http/caches", `{"data":{"cold":true,"size":20,
        "hit":{"responses":1,"bytes":10},"stale":{"responses":2,"bytes":20},
        "updating":{"responses":3,"bytes":30},"revalidated":{"responses":4,"bytes":40},
        "miss":{"responses":5,"bytes":50,"responses_written":1,"bytes_written":10},
        "expired":{"responses":6,"bytes":60,"responses_written":2,"bytes_written":20},
        "bypass":{"responses":7,"bytes":70,"responses_written":3,"bytes_written":30}}}`)
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	got := readings(c)
	for key, want := range map[string]float64{
		"state_cold": 1, "state_warm": 0, "size": 20,
		"served_responses": 10, "written_responses": 6, "bypassed_responses": 18,
		"served_bytes": 100, "written_bytes": 60, "bypassed_bytes": 180,
	} {
		assert.Equal(t, []float64{want}, got["http_cache_"+key], key)
	}
}

func TestCollector_PeerStates(t *testing.T) {
	c, api := newTestCollector(t)
	api.set("/api/8", `["http","stream"]`)
	api.set("/api/8/http", `["upstreams"]`)
	api.set("/api/8/stream", `["upstreams"]`)
	engine := collecttest.NewChartEngine(t, c)
	for _, state := range []string{"up", "down", "draining", "unavail", "checking", "unhealthy", "unknown"} {
		body := fmt.Sprintf(`{"app":{"zone":"shared","peers":[
			{"server":"localhost:80","name":"app","state":%q,"downtime":2345}]}}`, state)
		api.set("/api/8/http/upstreams", body)
		api.set("/api/8/stream/upstreams", body)
		collecttest.CollectPlan(t, c, engine)
		got := readings(c)
		for _, prefix := range []string{"http_upstream_server_", "stream_upstream_server_"} {
			assert.Equal(t, []float64{2}, got[prefix+"downtime"])
			var active []string
			for key, vals := range got {
				member, ok := strings.CutPrefix(key, prefix+"state_")
				if !ok {
					continue
				}
				require.Len(t, vals, 1)
				if vals[0] == 1 {
					active = append(active, member)
				} else {
					assert.Zero(t, vals[0])
				}
			}
			if state == "unknown" || (state == "draining" && strings.HasPrefix(prefix, "stream")) {
				assert.Empty(t, active)
			} else {
				assert.Equal(t, []string{state}, active)
			}
		}
	}
}

func TestCollector_PeerLifecycle(t *testing.T) {
	c, api := newTestCollector(t)
	api.set("/api/8", `["connections","http"]`)
	api.set("/api/8/http", `["upstreams"]`)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	poll := func() chartengine.Plan { return collecttest.CollectPlan(t, c, engine) }

	upstreams := string(readFile(t, "testdata/api-8/http_upstreams.json"))
	// Both peers were detected. A missing first sample must be a gap, even for state flags.
	api.set("/api/8/http/upstreams", "{}")
	first := poll()
	peerCharts := make(map[string]bool)
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["http_upstream_server_address"] != "" {
			peerCharts[a.ChartID] = true
		}
	}
	require.NotEmpty(t, peerCharts)
	checkPeers := func(plan chartengine.Plan, gap bool) {
		t.Helper()
		seen := make(map[string]bool)
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.UpdateChartAction); ok && peerCharts[a.ChartID] {
				seen[a.ChartID] = true
				for _, v := range a.Values {
					assert.Equal(t, gap, v.IsEmpty, "%s/%s", a.ChartID, v.Name)
				}
			}
		}
		assert.Equal(t, peerCharts, seen)
	}
	checkPeers(first, true)
	api.set("/api/8/http/upstreams", upstreams)
	checkPeers(poll(), false)

	api.set("/api/8/http/upstreams", "{}")
	checkPeers(poll(), true)
	api.set("/api/8/connections", "bad JSON")
	require.Error(t, failedCycle(t, c, t.Context()))
	api.set("/api/8/connections", `{"accepted":20}`)
	checkPeers(poll(), true)
	removed := make(map[string]bool)
	for _, action := range poll().Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok && peerCharts[a.ChartID] {
			removed[a.ChartID] = true
		}
	}
	assert.Equal(t, peerCharts, removed)

	// Stay absent beyond metric-store retention, then recreate the same instances.
	for range 12 {
		poll()
	}
	assert.NotContains(t, readings(c, metrix.ReadRaw()), "http_upstream_server_requests")
	api.set("/api/8/http/upstreams", upstreams)
	back := poll()
	recreated := make(map[string]bool)
	for _, action := range back.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && peerCharts[a.ChartID] {
			recreated[a.ChartID] = true
		}
	}
	assert.Equal(t, peerCharts, recreated)
	checkPeers(back, false)
}

func TestCollector_AbortAndRecover(t *testing.T) {
	c, api := newTestCollector(t)
	api.set("/api/8", `["connections"]`)
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	before := c.MetricStore().Read().CollectMeta()
	api.set("/api/8/connections", "invalid")
	require.ErrorContains(t, failedCycle(t, c, t.Context()), "no metrics")
	after := c.MetricStore().Read().CollectMeta()
	assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)
	assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
	assert.Empty(t, readings(c))
	assert.Equal(t, []float64{6079}, readings(c, metrix.ReadRaw())["connections_accepted"])

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, failedCycle(t, c, ctx), context.Canceled)
	api.set("/api/8/connections", `{"accepted":6080}`)
	collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, []float64{6080}, readings(c)["connections_accepted"])
}

func failedCycle(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cc := managed.CycleController()
	cc.BeginCycle()
	defer cc.AbortCycle()
	return c.Collect(ctx)
}

func readings(c *Collector, opts ...metrix.ReadOption) map[string][]float64 {
	out := make(map[string][]float64)
	c.MetricStore().Read(append(opts, metrix.ReadFlatten())...).ForEachSeries(func(name string, _ metrix.LabelView, v float64) {
		out[name] = append(out[name], v)
	})
	for _, v := range out {
		slices.Sort(v)
	}
	return out
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, b)
	return b
}

type testAPI struct {
	server    *httptest.Server
	mu        sync.Mutex
	responses map[string]string
	requests  map[string]int
}

func newTestCollector(t *testing.T) (*Collector, *testAPI) {
	t.Helper()
	api := &testAPI{
		responses: make(map[string]string),
		requests:  make(map[string]int),
	}
	for path, file := range map[string]string{
		"/api/":                      "api_versions",
		"/api/8":                     "endpoints_root",
		"/api/8/http":                "endpoints_http",
		"/api/8/stream":              "endpoints_stream",
		"/api/8/nginx":               "nginx",
		"/api/8/ssl":                 "ssl",
		"/api/8/connections":         "connections",
		"/api/8/resolvers":           "resolvers",
		"/api/8/http/requests":       "http_requests",
		"/api/8/http/caches":         "http_caches",
		"/api/8/http/server_zones":   "http_server_zones",
		"/api/8/http/location_zones": "http_location_zones",
		"/api/8/http/upstreams":      "http_upstreams",
		"/api/8/stream/server_zones": "stream_server_zones",
		"/api/8/stream/upstreams":    "stream_upstreams",
	} {
		api.responses[path] = string(readFile(t, "testdata/api-8/"+file+".json"))
	}
	notFound := readFile(t, "testdata/404.json")
	api.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		api.requests[r.URL.Path]++
		body := api.responses[r.URL.Path]
		api.mu.Unlock()
		if body == "" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(notFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(api.server.Close)
	c := New()
	c.URL = api.server.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, api
}

func (a *testAPI) set(path, body string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.responses[path] = body
}

func (a *testAPI) calls(path string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests[path]
}
