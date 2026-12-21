// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, fixture(t, "config.json"), fixture(t, "config.yaml"))
}

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertConfigSchemaMatchesMetadataWith(
		t,
		"config_schema.json",
		"metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		},
	)
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["bind"], New().Config)
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		url, pattern string
		wantErr      bool
	}{
		"default":               {url: New().URL},
		"XML with proxy prefix": {url: "https://dns.example.com/stats/xml/v3/"},
		"empty":                 {wantErr: true},
		"missing host":          {url: "http:///json/v1", wantErr: true},
		"wrong scheme":          {url: "ftp://dns.example.com/json/v1", wantErr: true},
		"wrong path":            {url: "http://dns.example.com/json/v1/server", wantErr: true},
		"invalid pattern":       {url: New().URL, pattern: "[", wantErr: true},
		"query string":          {url: "http://dns.example.com/json/v1?key=test-secret", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.URL = test.url
			c.PermitView = test.pattern
			c.Cleanup(t.Context())
			err := c.Init(t.Context())
			if test.wantErr {
				require.Error(t, err)
				assert.NotContains(t, err.Error(), "test-secret")
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for format, test := range map[string]struct {
		path string
		want map[string]float64
	}{
		"json": {path: "/json/v1", want: map[string]float64{
			"queries_total":                                36766967932,
			"notifications_total":                          390443,
			"update_requests_total":                        18836,
			"requests_ipv4_total":                          36767496594,
			"recursive_clients":                            74,
			"rcode_servfail_total":                         219515158,
			"transfers_failed_total":                       25132,
			"qtype_a_total":                                32327037206,
			`resolver_qtype_a_total{view="_default"}`:      3673673090,
			`resolver_servfail_total{view="_default"}`:     6523360,
			`resolver_active_fetches{view="_default"}`:     100,
			`resolver_rtt_10_total{view="_default"}`:       628295,
			`resolver_rtt_overflow_total{view="_default"}`: 27639,
			`cache_query_hits_total{view="_default"}`:      171622440929,
			`cache_query_misses_total{view="_default"}`:    5114505254,
			`cache_nodes{view="_default"}`:                 839357,
		}},
		"xml": {path: "/dns/xml/v3/", want: map[string]float64{
			"queries_total":                                36823356081,
			"notifications_total":                          390521,
			"update_requests_total":                        18839,
			"requests_ipv4_total":                          36823884979,
			"recursive_clients":                            64,
			"rcode_servfail_total":                         219790234,
			"transfers_failed_total":                       25155,
			"qtype_a_total":                                32377004350,
			`resolver_qtype_a_total{view="_default"}`:      3678445415,
			`resolver_servfail_total{view="_default"}`:     6533579,
			`resolver_active_fetches{view="_default"}`:     62,
			`resolver_rtt_10_total{view="_default"}`:       629577,
			`resolver_rtt_overflow_total{view="_default"}`: 27681,
			`cache_query_hits_total{view="_default"}`:      171876840110,
			`cache_query_misses_total{view="_default"}`:    5120854081,
			`cache_nodes{view="_default"}`:                 1000477,
		}},
	} {
		t.Run(format, func(t *testing.T) {
			c := newTestCollector(t, test.path, respond(fixture(t, "query-server."+format)))
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Subset(t, got, test.want)
			for key := range got {
				assert.NotContains(t, key, "_bind")
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

// BIND 9.18.39, server sections from the same three authoritative queries:
// an A answer, an empty AAAA answer and a nonexistent name. XML includes
// zeros, whereas JSON omits them, even the entire zone statistics group.
func TestCollector_AuthoritativeAnswers(t *testing.T) {
	var samples []map[string]float64
	for _, format := range []struct{ path, file string }{
		{"/json/v1", "authoritative.json"}, {"/xml/v3", "authoritative.xml"},
	} {
		c := newTestCollector(t, format.path, respond(fixture(t, format.file)))
		got, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Subset(t, got, map[string]float64{
			"queries_total":             3,
			"responses_total":           3,
			"positive_answers_total":    1,
			"empty_answers_total":       1,
			"nonexistent_domains_total": 1,
			"rcode_noerror_total":       2,
			"rcode_nxdomain_total":      1,
			"queries_tcp_total":         0,
			"recursive_clients":         0,
			"transfers_failed_total":    0,
		})
		samples = append(samples, got)
	}
	assert.Equal(t, samples[0], samples[1])
}

func TestCollector_ViewFilter(t *testing.T) {
	for name, test := range map[string]struct {
		pattern string
		want    map[string]float64
	}{
		"server only":   {pattern: "", want: map[string]float64{}},
		"internal only": {pattern: "!_default *", want: map[string]float64{"_bind": 509}},
		"all":           {pattern: "*", want: map[string]float64{"_bind": 509, "_default": 5114505254}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(
				t,
				"/json/v1",
				respond(fixture(t, "query-server.json")),
				func(c *Collector) { c.PermitView = test.pattern },
			)
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			got := make(map[string]float64)
			c.MetricStore().Read().ForEachByName("cache_query_misses_total", func(labels metrix.LabelView, v float64) {
				view, _ := labels.Get("view")
				got[view] = v
			})
			assert.Equal(t, test.want, got)
			assertSample(t, c, "queries_total", nil, 36766967932, metrix.MetricKindCounter)
		})
	}
}

func TestCollector_SparseStats(t *testing.T) {
	const body = `{"json-stats-version":"1.7","opcodes":{"QUERY":0},
        "qtypes":{"A":2,"TYPE115":5,"Others":7},"rcodes":{"NOTAUTH":3,"REFUSED":1},
        "views":{"office":{"resolver":{"stats":{},"cachestats":{"CacheNodes":2,"QueryHits":8}}}}}`
	c := newTestCollector(t, "/json/v1", respond([]byte(body)))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Subset(t, got, map[string]float64{
		"requests_ipv4_total":                    0,
		"recursive_clients":                      0,
		"qtype_a_total":                          2,
		"qtype_other_total":                      12,
		"rcode_refused_total":                    1,
		"rcode_other_total":                      3,
		`resolver_active_fetches{view="office"}`: 0,
	})
	assert.NotContains(t, got, "rcode_servfail_total")
	assert.NotContains(t, got, `cache_query_hits_total{view="office"}`)
	assert.NotContains(t, got, `resolver_qtype_a_total{view="office"}`)
	assertSample(t, c, "cache_nodes", metrix.Labels{
		"view": "office",
	}, 2, metrix.MetricKindGauge)
}

func TestCollector_FailedCycleAndRecovery(t *testing.T) {
	for name, test := range map[string]struct {
		path, file, body string
		status           int
	}{
		"HTTP error":         {path: "/json/v1", file: "query-server.json", status: 404},
		"truncated JSON":     {path: "/json/v1", file: "query-server.json", body: `{"json-stats-version":"1.7","opcodes":{"QUERY":1}`},
		"not statistics":     {path: "/json/v1", file: "query-server.json", body: `{}`},
		"status endpoint":    {path: "/json/v1", file: "query-server.json", body: `{"json-stats-version":"1.7","version":"9.18.39"}`},
		"negative counter":   {path: "/json/v1", file: "query-server.json", body: `{"json-stats-version":"1.7","opcodes":{"QUERY":-1}}`},
		"wrong XML root":     {path: "/xml/v3", file: "query-server.xml", body: `<html/>`},
		"missing XML server": {path: "/xml/v3", file: "query-server.xml", body: `<statistics version="3.13"/>`},
	} {
		t.Run(name, func(t *testing.T) {
			data := fixture(t, test.file)
			var fail atomic.Bool
			c := newTestCollector(t, test.path, func(w http.ResponseWriter, r *http.Request) {
				if !fail.Load() {
					w.Write(data)
					return
				}
				if test.status != 0 {
					w.WriteHeader(test.status)
				}
				w.Write([]byte(test.body))
			})
			engine := collecttest.NewChartEngine(t, c)
			collecttest.CollectPlan(t, c, engine)
			fail.Store(true)
			require.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.EqualValues(t, 1, meta.LastSuccessSeq)
			fail.Store(false)
			collecttest.CollectPlan(t, c, engine)
			assert.EqualValues(t, 2, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

// The chart engine replaces dots with underscores in IDs. The Agent rewrites
// percent signs and tildes in labels and treats all-underscore labels as empty.
func TestCollector_ViewLabels(t *testing.T) {
	const body = `{"json-stats-version":"1.7","opcodes":{"QUERY":0},"views":{
        "office.lan":{"resolver":{"stats":{"NumFetch":1}}},
        "office_2Elan":{"resolver":{"stats":{"NumFetch":2}}},
        "office:2Elan":{"resolver":{"stats":{"NumFetch":3}}},
        "office~lan":{"resolver":{"stats":{"NumFetch":4}}},
        "office_lan":{"resolver":{"stats":{"NumFetch":5}}},
        "office-lan":{"resolver":{"stats":{"NumFetch":6}}},
        "_":{"resolver":{"stats":{"NumFetch":7}}},
        "__":{"resolver":{"stats":{"NumFetch":8}}}}}`
	c := newTestCollector(t, "/json/v1", respond([]byte(body)))
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	got := make(map[string]float64)
	for view := range viewCharts(plan) {
		value, ok := c.MetricStore().Read().Value("resolver_active_fetches", metrix.Labels{
			"view": view,
		})
		require.True(t, ok)
		got[view] = value
	}
	assert.Equal(t, map[string]float64{
		"office:2Elan":   1,
		"office_2Elan":   2,
		"office:3A2Elan": 3,
		"office:7Elan":   4,
		"office_lan":     5,
		"office-lan":     6,
		":5F":            7,
		":5F:5F":         8,
	}, got)
}

func TestViewLabel_AgentLengthLimit(t *testing.T) {
	// BIND accepts view names longer than the Agent's 799-byte label value limit.
	for _, prefix := range []string{strings.Repeat("a", 800), strings.Repeat(".", 300)} {
		a := viewLabel(prefix + "1")
		b := viewLabel(prefix + "2")
		assert.LessOrEqual(t, len(a), 799)
		assert.LessOrEqual(t, len(b), 799)
		assert.NotEqual(t, a, b)
	}
}

func TestCollector_ViewLifecycle(t *testing.T) {
	const both = `{"json-stats-version":"1.7","opcodes":{"QUERY":3},"views":{
        "office.lan":{"resolver":{"stats":{"NumFetch":4}}},
        "office_lan":{"resolver":{"stats":{"NumFetch":9}}}}}`
	const one = `{"json-stats-version":"1.7","opcodes":{"QUERY":4},"views":{
        "office_lan":{"resolver":{"stats":{}}}}}`
	var data atomic.Value
	data.Store(both)
	c := newTestCollector(t, "/json/v1", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(data.Load().(string)))
	})
	engine := collecttest.NewChartEngine(t, c)
	initial := viewCharts(collecttest.CollectPlan(t, c, engine))
	require.NotEmpty(t, initial["office:2Elan"])
	require.NotEmpty(t, initial["office_lan"])
	assert.Equal(t, len(initial["office:2Elan"]), len(initial["office_lan"]))
	assertSample(t, c, "resolver_active_fetches", metrix.Labels{
		"view": "office:2Elan",
	}, 4, metrix.MetricKindGauge)
	assertSample(t, c, "resolver_active_fetches", metrix.Labels{
		"view": "office_lan",
	}, 9, metrix.MetricKindGauge)

	data.Store(one)
	var removed []string
	for range 12 {
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			if a, ok := action.(chartengine.RemoveChartAction); ok {
				removed = append(removed, a.ChartID)
			}
		}
	}
	assert.ElementsMatch(t, initial["office:2Elan"], removed)
	assertSample(t, c, "resolver_active_fetches", metrix.Labels{
		"view": "office_lan",
	}, 0, metrix.MetricKindGauge)
	data.Store(both)
	restored := viewCharts(collecttest.CollectPlan(t, c, engine))
	assert.ElementsMatch(t, initial["office:2Elan"], restored["office:2Elan"])
}

func TestCollector_Cancellation(t *testing.T) {
	c := newTestCollector(t, "/json/v1", respond(fixture(t, "query-server.json")))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func viewCharts(plan chartengine.Plan) map[string][]string {
	result := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["view"] != "" {
			result[a.Labels["view"]] = append(result[a.Labels["view"]], a.ChartID)
		}
	}
	return result
}

func assertSample(t *testing.T, c *Collector, name string, labels metrix.Labels, want float64, kind metrix.MetricKind) {
	t.Helper()
	reader := c.MetricStore().Read()
	got, ok := reader.Value(name, labels)
	require.True(t, ok, name)
	assert.Equal(t, want, got, name)
	meta, ok := reader.SeriesMeta(name, labels)
	require.True(t, ok, name)
	assert.Equal(t, kind, meta.Kind, name)
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func respond(data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { w.Write(data) }
}

func newTestCollector(t *testing.T, path string, handler http.HandlerFunc, options ...func(*Collector)) *Collector {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, strings.TrimSuffix(path, "/")+"/server", r.URL.Path)
		assert.Equal(t, http.MethodGet, r.Method)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	c := New()
	c.URL = server.URL + path
	for _, option := range options {
		option(c)
	}
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
