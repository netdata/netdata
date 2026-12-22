// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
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

func TestArtifacts(t *testing.T) {
	creator := collectorapi.DefaultRegistry["nats"]
	require.NotNil(t, creator.CreateV2)
	c := creator.CreateV2().(*Collector)
	// The existing form retries detection after 60s while the job default is zero.
	collecttest.AssertConfigSchemaDefaults(t, creator, c.Config, "autodetection_retry")
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), c.ChartTemplateYAML(), nil)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		configure func(*Collector)
		wantErr   string
	}{
		"defaults":    {},
		"missing URL": {configure: func(c *Collector) { c.URL = "" }, wantErr: "URL required"},
		"invalid CA":  {configure: func(c *Collector) { c.TLSCA = "testdata/missing.pem" }, wantErr: "init HTTP client"},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Cleanup(t.Context())
			if tc.configure != nil {
				tc.configure(c)
			}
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

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		mode, query string
	}{
		"default":           {mode: "default"},
		"JetStream enabled": {mode: "js-enabled-only", query: "js-enabled-only=true"},
		"JetStream server":  {mode: "js-server-only", query: "js-server-only=true"},
	} {
		t.Run(name, func(t *testing.T) {
			c := testCollector(t, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/healthz" {
					assert.Equal(t, tc.query, r.URL.RawQuery)
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"status":"error"}`)
					return true
				}
				if r.URL.Path == "/jsz" {
					_, _ = io.WriteString(w, `{"disabled":true}`)
					return true
				}
				return false
			})
			c.HealthzCheck = tc.mode
			require.NoError(t, c.Check(t.Context()))
			assert.Empty(t, samples(c))
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			got := samples(c)
			assert.Equal(t, []float64{0}, got["health_status:ok"])
			assert.Equal(t, []float64{1}, got["health_status:error"])
			assert.Equal(t, []float64{0}, got["jetstream_enabled"])
			assert.Equal(t, []float64{1}, got["jetstream_disabled"])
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
