// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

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
	for name, tc := range map[string]struct {
		configure func(*Collector)
		wantErr   string
	}{
		"defaults": {
			configure: func(*Collector) {},
		},
		"missing URL": {
			configure: func(c *Collector) { c.URL = "" },
			wantErr:   "'url' not set",
		},
		"unreadable CA": {
			configure: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr:   "init HTTP client",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			tc.configure(c)

			err := c.Init(t.Context())

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_CleanupBeforeInit(t *testing.T) {
	assert.NotPanics(t, func() { New().Cleanup(t.Context()) })
}

func TestCollector_Check(t *testing.T) {
	c := testCollector(t, nil)

	require.NoError(t, c.Check(t.Context()))

	assert.Empty(t, samples(c))
}

func TestCollector_CheckFailsOnRefusedConnection(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())

	require.Error(t, c.Check(t.Context()))
}

func TestCollector_HealthCheck(t *testing.T) {
	const healthy, unhealthy = `{"status":"ok"}`, `{"status":"unavailable","error":"JetStream not enabled"}`

	for name, tc := range map[string]struct {
		mode      string
		code      int
		body      string
		wantQuery string
		wantOK    float64
		wantErr   string
	}{
		"default":                          {mode: "default", code: 200, body: healthy, wantOK: 1},
		"JetStream runs":                   {mode: "js-enabled-only", code: 200, body: healthy, wantQuery: "js-enabled-only=true", wantOK: 1},
		"connections only":                 {mode: "js-server-only", code: 200, body: healthy, wantQuery: "js-server-only=true", wantOK: 1},
		"unavailable":                      {mode: "default", code: 503, body: unhealthy},
		"error":                            {mode: "default", code: 500, body: `{"status":"error"}`},
		"another code is not a status":     {mode: "default", code: 404, body: healthy, wantErr: "HTTP status code: 404"},
		"response without a health status": {mode: "default", code: 200, body: `{}`, wantErr: "returned no status"},
	} {
		t.Run(name, func(t *testing.T) {
			c := testCollector(t, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != urlPathHealthz {
					return false
				}
				assert.Equal(t, tc.wantQuery, r.URL.RawQuery)
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
				return true
			})
			c.HealthzCheck = tc.mode

			if tc.wantErr != "" {
				require.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
				return
			}
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

			got := samples(c)
			assert.Equal(t, []float64{tc.wantOK}, got["health_status:ok"])
			assert.Equal(t, []float64{1 - tc.wantOK}, got["health_status:error"])
		})
	}
}

func TestCollector_JetStreamDisabled(t *testing.T) {
	c := testCollector(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != urlPathJsz {
			return false
		}
		_, _ = io.WriteString(w, `{"disabled":true}`)
		return true
	})

	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

	got := samples(c)
	assert.Equal(t, []float64{0}, got["jetstream_enabled"])
	assert.Equal(t, []float64{1}, got["jetstream_disabled"])
}

func TestCollector_IncompleteResponses(t *testing.T) {
	gap := math.NaN()

	for name, tc := range map[string]struct {
		path, body string
		want       map[string][]float64
	}{
		"server uptime": {
			path: urlPathVarz,
			body: `{"server_id":"a","uptime":"soon","cpu":1.9,"connections":3}`,
			want: map[string][]float64{"server_uptime": {gap}, "server_cpu": {1}, "server_connections": {3}},
		},
		"gateway connection uptime": {
			path: urlPathGatewayz,
			body: `{"outbound_gateways":{"b":{"connection":{"cid":1,"uptime":"soon","in_bytes":5}}}}`,
			want: map[string][]float64{"outbound_uptime": {gap}, "outbound_in_bytes": {5}},
		},
		"gateway without a connection": {
			path: urlPathGatewayz,
			body: `{"outbound_gateways":{"b":{"connection":null}},"inbound_gateways":{"b":[{"connection":null}]}}`,
			want: map[string][]float64{"outbound_uptime": nil, "inbound_uptime": nil},
		},
		"leaf node round-trip time": {
			path: urlPathLeafz,
			body: `{"leafs":[{"account":"a","ip":"127.0.0.1","port":1,"rtt":"","in_bytes":5}]}`,
			want: map[string][]float64{"leaf_rtt": {gap}, "leaf_in_bytes": {5}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := testCollector(t, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != tc.path {
					return false
				}
				_, _ = io.WriteString(w, tc.body)
				return true
			})

			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

			got := samples(c)
			for metric, want := range tc.want {
				assert.True(t, slices.EqualFunc(want, got[metric], func(a, b float64) bool {
					return a == b || math.IsNaN(a) && math.IsNaN(b)
				}), "%s: want %v, got %v", metric, want, got[metric])
			}
		})
	}
}

func TestCollector_EntityLabels(t *testing.T) {
	c := testCollector(t, func(w http.ResponseWriter, r *http.Request) bool {
		body, ok := map[string]string{
			urlPathVarz:     `{"server_id":"id","server_name":"name","cluster":{"name":"local"}}`,
			urlPathAccstatz: `{"account_statz":[{"acc":"AKEY","name":"tag"}]}`,
			urlPathRoutez:   `{"routes":[{"rid":5,"remote_id":"peer"}]}`,
			urlPathGatewayz: `{"name":"local","outbound_gateways":{"out":{"connection":{"cid":6}}},` +
				`"inbound_gateways":{"in":[{"connection":{"cid":7}}]}}`,
			urlPathLeafz: `{"leafs":[{"name":"leaf","account":"app","ip":"192.0.2.1","port":8}]}`,
		}[r.URL.Path]
		if ok {
			_, _ = io.WriteString(w, body)
		}
		return ok
	})

	got := make(map[string]map[string]string)
	for _, a := range collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)).Actions {
		if ch, ok := a.(chartengine.CreateChartAction); ok {
			got[ch.Meta.Context] = ch.Labels
		}
	}

	for context, want := range map[string]map[string]string{
		"nats.server_traffic":  {},
		"nats.account_traffic": {"account": "AKEY"},
		"nats.route_traffic":   {"route_id": "5", "remote_id": "peer"},
		"nats.outbound_gateway_conn_traffic": {
			"gateway":        "local",
			"remote_gateway": "out",
			"cid":            "6",
		},
		"nats.inbound_gateway_conn_traffic": {
			"gateway":        "local",
			"remote_gateway": "in",
			"cid":            "7",
		},
		"nats.leaf_node_conn_traffic": {
			"remote_name": "leaf",
			"account":     "app",
			"ip":          "192.0.2.1",
			"port":        "8",
		},
	} {
		want["server_id"], want["server_name"], want["cluster_name"] = "id", "name", "local"
		assert.Equal(t, want, got[context], context)
	}
}

func TestParseUptime(t *testing.T) {
	const day = 24 * time.Hour

	for uptime, want := range map[string]time.Duration{
		"0s":            0,
		"6s":            6 * time.Second,
		"5m6s":          5*time.Minute + 6*time.Second,
		"4h5m6s":        4*time.Hour + 5*time.Minute + 6*time.Second,
		"3d4h5m6s":      3*day + 4*time.Hour + 5*time.Minute + 6*time.Second,
		"2y3d4h5m6s":    (2*365+3)*day + 4*time.Hour + 5*time.Minute + 6*time.Second,
		"1y0d0h0m0s":    365 * day,
		"10y364d0h0m1s": (10*365+364)*day + time.Second,
	} {
		t.Run(uptime, func(t *testing.T) {
			got, err := parseUptime(uptime)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}

	for _, uptime := range []string{"", "6", "s", "3d", "xd4h5m6s", "1d2y3s", "5m6s7"} {
		t.Run("invalid "+uptime, func(t *testing.T) {
			_, err := parseUptime(uptime)
			assert.Error(t, err)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c := testCollector(t, nil)
	require.NoError(t, c.Check(t.Context()))
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assert.Equal(t, map[string][]float64{
		"health_status:ok":          {1},
		"health_status:error":       {0},
		"server_in_bytes":           {62024985},
		"server_out_bytes":          {529775656},
		"server_in_msgs":            {916475},
		"server_out_msgs":           {2546840},
		"server_connections":        {44},
		"server_total_connections":  {74932},
		"server_cpu":                {10},
		"server_mem":                {95731712},
		"server_uptime":             {339394},
		"http_requests:/":           {5710},
		"http_requests:/accountz":   {2201},
		"http_requests:/accstatz":   {6},
		"http_requests:/connz":      {3649},
		"http_requests:/gatewayz":   {2204},
		"http_requests:/healthz":    {3430},
		"http_requests:/ipqueuesz":  {0},
		"http_requests:/jsz":        {2958},
		"http_requests:/leafz":      {9},
		"http_requests:/raftz":      {0},
		"http_requests:/routez":     {2202},
		"http_requests:/stacksz":    {0},
		"http_requests:/subsz":      {4412},
		"http_requests:/varz":       {7114},
		"jetstream_enabled":         {1},
		"jetstream_disabled":        {0},
		"jetstream_streams":         {198},
		"jetstream_consumers":       {9},
		"jetstream_messages":        {5670},
		"jetstream_bytes":           {114419224},
		"jetstream_memory":          {128},
		"jetstream_storage":         {114419224},
		"jetstream_api_total":       {936916},
		"jetstream_api_errors":      {588},
		"jetstream_api_inflight":    {0},
		"account_connections":       {0, 0, 44},
		"account_total_connections": {0, 0, 44},
		"account_subscriptions":     {5, 220, 1133},
		"account_leaf_nodes":        {0, 0, 0},
		"account_slow_consumers":    {0, 0, 1},
		"account_received_bytes":    {0, 0, 62023455},
		"account_sent_bytes":        {0, 0, 529749990},
		"account_received_msgs":     {0, 0, 916392},
		"account_sent_msgs":         {0, 0, 2546732},
		"route_in_bytes":            {4},
		"route_out_bytes":           {4},
		"route_in_msgs":             {1},
		"route_out_msgs":            {1},
		"route_subscriptions":       {1},
		"inbound_in_bytes":          {0, 0, 0},
		"inbound_out_bytes":         {0, 0, 0},
		"inbound_in_msgs":           {0, 0, 0},
		"inbound_out_msgs":          {0, 0, 0},
		"inbound_subscriptions":     {0, 0, 0},
		"inbound_uptime":            {6, 6, 6},
		"outbound_in_bytes":         {0, 0},
		"outbound_out_bytes":        {0, 0},
		"outbound_in_msgs":          {0, 0},
		"outbound_out_msgs":         {0, 0},
		"outbound_subscriptions":    {0, 0},
		"outbound_uptime":           {6, 6},
		"leaf_in_bytes":             {0},
		"leaf_out_bytes":            {1280000},
		"leaf_in_msgs":              {0},
		"leaf_out_msgs":             {10000},
		"leaf_subscriptions":        {1},
		"leaf_rtt":                  {200},
	}, samples(c))

	var endpoints []string
	for _, a := range plan.Actions {
		if ch, ok := a.(chartengine.CreateChartAction); ok {
			assert.Contains(t, ch.Labels, "cluster_name")
			assert.NotEmpty(t, ch.Labels["server_id"])
			assert.Equal(t, "us-south-nats-demo", ch.Labels["server_name"])
			if path, ok := ch.Labels["http_endpoint"]; ok {
				endpoints = append(endpoints, path)
			}
		}
	}
	assert.ElementsMatch(t, httpEndpoints, endpoints)
}

func samples(c *Collector, opts ...metrix.ReadOption) map[string][]float64 {
	out := make(map[string][]float64)
	c.MetricStore().
		Read(append(opts, metrix.ReadFlatten())...).
		ForEachSeries(func(name string, labels metrix.LabelView, v float64) {
			if state, ok := labels.Get("health_status"); ok {
				name += ":" + state
			}
			if path, ok := labels.Get("http_endpoint"); ok {
				name += ":" + path
			}
			out[name] = append(out[name], v)
		})
	for _, v := range out {
		slices.Sort(v)
	}
	return out
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func testCollector(t *testing.T, override func(http.ResponseWriter, *http.Request) bool) *Collector {
	t.Helper()
	data := map[string][]byte{}
	for _, path := range []string{"/varz", "/accstatz", "/routez", "/gatewayz", "/leafz", "/jsz"} {
		data[path] = readFile(t, "testdata/v2.10.24"+path+".json")
	}
	data["/healthz"] = readFile(t, "testdata/v2.10.24/healthz-ok.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/accstatz" {
			assert.Equal(t, "unused=1", r.URL.RawQuery)
		}
		if override != nil && override(w, r) {
			return
		}
		if b, ok := data[r.URL.Path]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
