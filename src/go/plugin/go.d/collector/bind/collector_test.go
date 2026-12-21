// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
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
			"queries_total":                                                    36766967932,
			"notifications_total":                                              390443,
			"update_requests_total":                                            18836,
			`requests_by_ip_total{ip_version="IPv4"}`:                          36767496594,
			"uptime_seconds":                                                   24705261,
			`queries_by_transport_total{transport="UDP"}`:                      36455909449,
			`queries_by_transport_total{transport="TCP"}`:                      4226324,
			"qtype_cname_total":                                                534171,
			"qtype_ds_total":                                                   1687895,
			"qtype_dnskey_total":                                               143483,
			"qtype_other_total":                                                806854,
			`resolver_qtype_cname_total{view="_default"}`:                      38153754,
			`resolver_qtype_ds_total{view="_default"}`:                         973892,
			`resolver_qtype_dnskey_total{view="_default"}`:                     182224,
			`resolver_qtype_other_total{view="_default"}`:                      877129,
			"resolver_mismatches_total":                                        20050151,
			`resolver_active_queries{transport="UDP"}`:                         91,
			`resolver_active_queries{transport="TCP"}`:                         0,
			`zone_notifications_total{direction="sent",ip_version="IPv4"}`:     992661,
			`zone_notifications_total{direction="sent",ip_version="IPv6"}`:     691098,
			`zone_notifications_total{direction="received",ip_version="IPv4"}`: 376341,
			`axfr_requests_total{ip_version="IPv4"}`:                           2044,
			`ixfr_requests_total{ip_version="IPv4"}`:                           22794,
			`resolver_queries_total{ip_version="IPv4",view="_default"}`:        4503685324,
			`resolver_responses_total{ip_version="IPv6",view="_default"}`:      151,
			`resolver_lame_delegations_total{view="_default"}`:                 1975334,
			`resolver_truncated_responses_total{view="_default"}`:              14015078,
			`resolver_edns_failures_total{view="_default"}`:                    3982564,
			`cache_tree_memory_bytes{view="_default"}`:                         489426131,
			"recursive_clients":                                                74,
			"rcode_servfail_total":                                             219515158,
			"transfers_failed_total":                                           25132,
			"qtype_a_total":                                                    32327037206,
			`resolver_qtype_a_total{view="_default"}`:                          3673673090,
			`resolver_servfail_total{view="_default"}`:                         6523360,
			`resolver_active_fetches{view="_default"}`:                         100,
			`resolver_rtt_10_total{view="_default"}`:                           628295,
			`resolver_rtt_overflow_total{view="_default"}`:                     27639,
			`cache_query_hits_total{view="_default"}`:                          171622440929,
			`cache_query_misses_total{view="_default"}`:                        5114505254,
			`cache_nodes{view="_default"}`:                                     839357,
		}},
		"xml": {path: "/dns/xml/v3/", want: map[string]float64{
			"queries_total":                                                    36823356081,
			"notifications_total":                                              390521,
			"update_requests_total":                                            18839,
			`requests_by_ip_total{ip_version="IPv4"}`:                          36823884979,
			"uptime_seconds":                                                   24724945,
			`queries_by_transport_total{transport="UDP"}`:                      36511992002,
			`queries_by_transport_total{transport="TCP"}`:                      4233061,
			"qtype_cname_total":                                                535141,
			"qtype_ds_total":                                                   1688561,
			"qtype_dnskey_total":                                               143600,
			"qtype_other_total":                                                808468,
			`resolver_qtype_cname_total{view="_default"}`:                      38213966,
			`resolver_qtype_ds_total{view="_default"}`:                         974240,
			`resolver_qtype_dnskey_total{view="_default"}`:                     182399,
			`resolver_qtype_other_total{view="_default"}`:                      880200,
			"resolver_mismatches_total":                                        20059475,
			`resolver_active_queries{transport="UDP"}`:                         58,
			`resolver_active_queries{transport="TCP"}`:                         1,
			`zone_notifications_total{direction="sent",ip_version="IPv4"}`:     992895,
			`zone_notifications_total{direction="sent",ip_version="IPv6"}`:     691254,
			`zone_notifications_total{direction="received",ip_version="IPv4"}`: 376354,
			`axfr_requests_total{ip_version="IPv4"}`:                           2047,
			`ixfr_requests_total{ip_version="IPv4"}`:                           22814,
			`resolver_queries_total{ip_version="IPv4",view="_default"}`:        4509791268,
			`resolver_responses_total{ip_version="IPv6",view="_default"}`:      152,
			`resolver_lame_delegations_total{view="_default"}`:                 1979599,
			`resolver_truncated_responses_total{view="_default"}`:              14028716,
			`resolver_edns_failures_total{view="_default"}`:                    3987571,
			`cache_tree_memory_bytes{view="_default"}`:                         642752571,
			"recursive_clients":                                                64,
			"rcode_servfail_total":                                             219790234,
			"transfers_failed_total":                                           25155,
			"qtype_a_total":                                                    32377004350,
			`resolver_qtype_a_total{view="_default"}`:                          3678445415,
			`resolver_servfail_total{view="_default"}`:                         6533579,
			`resolver_active_fetches{view="_default"}`:                         62,
			`resolver_rtt_10_total{view="_default"}`:                           629577,
			`resolver_rtt_overflow_total{view="_default"}`:                     27681,
			`cache_query_hits_total{view="_default"}`:                          171876840110,
			`cache_query_misses_total{view="_default"}`:                        5120854081,
			`cache_nodes{view="_default"}`:                                     1000477,
		}},
	} {
		t.Run(format, func(t *testing.T) {
			body := fixture(t, "query-server."+format)
			var requests atomic.Int32
			c := newTestCollector(t, test.path, func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Write(body)
			})
			require.NoError(t, c.Check(t.Context()))
			require.EqualValues(t, 1, requests.Swap(0))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			require.EqualValues(t, 1, requests.Load(), "one /server snapshot per collection")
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
			"queries_total":                               3,
			"responses_total":                             3,
			"positive_answers_total":                      1,
			"empty_answers_total":                         1,
			"nonexistent_domains_total":                   1,
			"rcode_noerror_total":                         2,
			"rcode_nxdomain_total":                        1,
			`queries_by_transport_total{transport="TCP"}`: 0,
			"recursive_clients":                           0,
			"transfers_failed_total":                      0,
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

// The verbose XML from BIND 9.11.3 confirms these counters are unsupported,
// even though JSON 1.2 looks like an idle server with zero-valued counters.
func TestCollector_UnsupportedCounters(t *testing.T) {
	for _, format := range []struct{ path, file string }{
		{"/json/v1", "query-server.json"}, {"/xml/v3", "query-server.xml"},
	} {
		t.Run(format.file, func(t *testing.T) {
			c := newTestCollector(t, format.path, respond(fixture(t, format.file)))
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			for _, name := range []string{
				"recursive_client_limit_drops_total", "stale_answer_attempts_total",
				"stale_answers_total", "cache_prefetches_total",
				`resolver_client_quota_total{view="_default"}`,
			} {
				_, found := got[name]
				assert.False(t, found, "unexpected measurement for %s", name)
			}
		})
	}
}

func TestCollector_JSONCounterAvailability(t *testing.T) {
	for version, tc := range map[string]struct {
		stale, limit, quota bool
	}{
		"unknown":       {},
		"9.12.0":        {stale: true},
		"9.16.0":        {stale: true, limit: true},
		"9.18.15":       {stale: true, limit: true},
		"9.18.16-1+deb": {stale: true, limit: true, quota: true},
		"9.20.11":       {stale: true, limit: true, quota: true},
	} {
		t.Run(version, func(t *testing.T) {
			body := `{"json-stats-version":"1.7","version":"` + version + `","opcodes":{"QUERY":0},
				"views":{"office":{"resolver":{"stats":{}}}}}`
			c := newTestCollector(t, "/json/v1", respond([]byte(body)))
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			for name, want := range map[string]bool{
				"stale_answer_attempts_total":                tc.stale,
				"stale_answers_total":                        tc.stale,
				"cache_prefetches_total":                     tc.stale,
				"recursive_client_limit_drops_total":         tc.limit,
				`resolver_client_quota_total{view="office"}`: tc.quota,
			} {
				v, found := got[name]
				assert.Equal(t, want, found, name)
				assert.Zero(t, v, name)
			}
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
		`requests_by_ip_total{ip_version="IPv4"}`: 0,
		"recursive_clients":                       0,
		"qtype_a_total":                           2,
		"qtype_other_total":                       12,
		"rcode_refused_total":                     1,
		"rcode_other_total":                       3,
		`resolver_active_fetches{view="office"}`:  0,
	})
	assert.NotContains(t, got, "uptime_seconds")
	assert.NotContains(t, got, `cache_tree_memory_bytes{view="office"}`)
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

func TestCollector_DiagnosticCounters(t *testing.T) {
	// Server dispatch and per-view statistics use the same schema. BIND
	// increments socket and mismatch counters on the shared dispatcher.
	const body = `{"json-stats-version":"1.7","opcodes":{"QUERY":27},
        "nsstats":{"RecLimitDropped":1,"QryTryStale":9,"QryUsedStale":7,"Prefetch":4,
           "RPZRewrites":2,"ReqBadSIG":3,"ReqBadEDNSVer":5},
        "resstats":{"QuerySockFail":11,"QueryAbort":6,"Mismatch":8,"QueryCurTCP":5},
        "zonestats":{"NotifyInv6":13,"NotifyRej":10,"AXFRReqv6":2,"IXFRReqv6":3},
        "views":{"office":{"resolver":{
            "stats":{"QuerySockFail":0,"QueryAbort":0,"Mismatch":0,"QueryCurTCP":0,
                "ZoneQuota":1,"ServerQuota":2,"ClientQuota":3,"EDNS0Fail":4,"Truncated":5,"Lame":6},
            "cachestats":{"TreeMemInUse":100,"HeapMemInUse":50}}},
            "_bind":{"resolver":{"stats":{"ServerQuota":10}}}}}`
	c := newTestCollector(t, "/json/v1", respond([]byte(body)))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Subset(t, got, map[string]float64{
		"recursive_client_limit_drops_total":                               1,
		"stale_answer_attempts_total":                                      9,
		"stale_answers_total":                                              7,
		"cache_prefetches_total":                                           4,
		"policy_rewrites_total":                                            2,
		"invalid_signatures_total":                                         3,
		"unsupported_edns_versions_total":                                  5,
		"resolver_socket_failures_total":                                   11,
		"resolver_query_aborts_total":                                      6,
		"resolver_mismatches_total":                                        8,
		`resolver_active_queries{transport="UDP"}`:                         0,
		`zone_notifications_total{direction="received",ip_version="IPv6"}`: 13,
		"rejected_notifications_total":                                     10,
		`axfr_requests_total{ip_version="IPv6"}`:                           2,
		`ixfr_requests_total{ip_version="IPv6"}`:                           3,
		`resolver_zone_quota_total{view="office"}`:                         1,
		`resolver_server_quota_total{view="office"}`:                       2,
		`resolver_client_quota_total{view="office"}`:                       3,
		`resolver_edns_failures_total{view="office"}`:                      4,
		`resolver_truncated_responses_total{view="office"}`:                5,
		`resolver_lame_delegations_total{view="office"}`:                   6,
	})
	assert.NotContains(t, got, `resolver_mismatches_total{view="office"}`)
	assert.NotContains(t, got, `resolver_server_quota_total{view="_bind"}`)
	assertSample(t, c, "resolver_active_queries", metrix.Labels{
		"transport": "TCP",
	}, 5, metrix.MetricKindGauge)
	assertSample(t, c, "cache_tree_memory_bytes", metrix.Labels{
		"view": "office",
	}, 100, metrix.MetricKindGauge)
	assertSample(t, c, "cache_heap_memory_bytes", metrix.Labels{
		"view": "office",
	}, 50, metrix.MetricKindGauge)
}

func TestCollector_Uptime(t *testing.T) {
	for name, tc := range map[string]struct {
		boot  string
		valid bool
		want  float64
	}{
		"same clock":   {boot: "2026-01-01T04:59:54.001+02:00", valid: true, want: 6},
		"just started": {boot: "2026-01-01T03:00:00.500Z", valid: true},
		"invalid":      {boot: "invalid"},
		"future":       {boot: "2026-01-01T03:00:01Z"},
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"json-stats-version":"1.7","opcodes":{"QUERY":1},
				"boot-time":"` + tc.boot + `","current-time":"2026-01-01T03:00:00.500Z"}`
			c := newTestCollector(t, "/json/v1", respond([]byte(body)))
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, float64(1), got["queries_total"])
			if tc.valid {
				assertSample(t, c, "uptime_seconds", nil, tc.want, metrix.MetricKindGauge)
			} else {
				assert.NotContains(t, got, "uptime_seconds")
			}
		})
	}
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
	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(data, &metadata))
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
	created := make(map[string][]string)
	for _, file := range []string{"query-server.json", "authoritative.json"} {
		c := newTestCollector(t, "/json/v1", respond(fixture(t, file)))
		plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.CreateChartAction); ok {
				labels := slices.Sorted(maps.Keys(a.Labels))
				assert.Equal(t, documented[a.Meta.Context], labels, a.ChartID)
				created[a.Meta.Context] = labels
			}
		}
	}
	assert.Equal(t, documented, created)
}
