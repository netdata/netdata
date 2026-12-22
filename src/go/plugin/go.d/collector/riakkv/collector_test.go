// SPDX-License-Identifier: GPL-3.0-or-later

package riakkv

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := readFile(t, "testdata/config.json")
	configYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr string
	}{
		"default config": {},
		"missing URL": {
			prepare: func(c *Collector) { c.URL = "" },
			wantErr: "config validation: 'url' not set",
		},
		"URL without scheme": {
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8098/stats" },
			wantErr: "config validation: the URL cannot be parsed",
		},
		"missing TLS CA": {
			prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr: "init HTTP client",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.prepare != nil {
				test.prepare(c)
			}
			err := c.Init(t.Context())
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	// Only the older Search engine, which Riak 2.0 replaced, has these.
	isOldSearchStat := func(name string) bool { return strings.HasPrefix(name, "riak_search_") }
	isSearchStat := func(name string) bool { return strings.HasPrefix(name, "search_") || isOldSearchStat(name) }

	tests := map[string]struct {
		fixture string
		// missing reports the charted statistics that the fixture does not have.
		missing func(name string) bool
	}{
		"Riak KV 2.2.3":             {fixture: "testdata/v2.2.3/stats.json", missing: isSearchStat},
		"Riak KV 2.2.3 with Search": {fixture: "testdata/v2.2.3/stats-search.json", missing: isOldSearchStat},
		"Riak KV 3.4.2":             {fixture: "testdata/v3.4.2/stats.json", missing: isSearchStat},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data := readFile(t, test.fixture)
			c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/stats", r.URL.RequestURI())
				_, _ = w.Write(data)
			})

			var response map[string]any
			require.NoError(t, json.Unmarshal(data, &response))
			want := make(map[string]float64)
			for name := range c.metrics {
				if test.missing(name) {
					assert.NotContains(t, response, name)
				} else if assert.IsType(t, float64(0), response[name], name) {
					want[name] = response[name].(float64)
				}
			}

			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestCollector_ChartsShowEveryStatistic(t *testing.T) {
	c := New()
	response := make(map[string]float64)
	var want []int64
	for name := range c.metrics {
		value := len(response) + 1
		response[name] = float64(value)
		want = append(want, int64(value))
	}
	body, err := json.Marshal(response)
	require.NoError(t, err)

	c = newTestCollector(t, respond(string(body)))
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	gaps, values := splitUpdates(plan)
	assert.Empty(t, gaps)
	assert.ElementsMatch(t, want, values)
	charts, err := collecttest.ChartTemplateCharts(chartTemplateYAML)
	require.NoError(t, err)
	var dimensions int
	for _, chart := range charts {
		dimensions += len(chart.Dimensions)
	}
	assert.Len(t, values, dimensions, "a chart shows a statistic that is not collected")
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	// Only the charts of rates may use counters.
	for _, action := range plan.Actions {
		if dim, ok := action.(chartengine.CreateDimensionAction); ok {
			isRate := strings.HasSuffix(dim.ChartMeta.Units, "/s")
			assert.Equal(t, isRate, dim.Algorithm == "incremental", "%s/%s", dim.ChartID, dim.Name)
		}
	}
}

func TestCollector_StatisticWithoutNumber(t *testing.T) {
	tests := map[string]string{
		"missing":                     `{"node_gets_total":5}`,
		"null":                        `{"node_gets_total":5,"node_puts_total":null}`,
		"turned off in Riak KV 2.2.3": `{"node_gets_total":5,"node_puts_total":"undefined"}`,
		"turned off in Riak KV 3.2.6": `{"node_gets_total":5,"node_puts_total":"disabled"}`,
	}

	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			response := `{"node_gets_total":4,"node_puts_total":0}`
			c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(response)) })
			engine := collecttest.NewChartEngine(t, c)

			gaps, values := splitUpdates(collecttest.CollectPlan(t, c, engine))
			assert.Empty(t, gaps)
			assert.ElementsMatch(t, []int64{4, 0}, values)

			response = body
			gaps, values = splitUpdates(collecttest.CollectPlan(t, c, engine))
			assert.Len(t, gaps, 1)
			assert.Equal(t, []int64{5}, values)
		})
	}
}

func TestCollector_LateStatistic(t *testing.T) {
	// Riak 2.x answers for some seconds after its start without the statistics of Search.
	response := `{"node_gets_total":4}`
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(response)) })
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	_, values := splitUpdates(collecttest.CollectPlan(t, c, engine))
	assert.Equal(t, []int64{4}, values)

	response = `{"node_gets_total":5,"search_query_throughput_count":7}`
	_, values = splitUpdates(collecttest.CollectPlan(t, c, engine))
	assert.ElementsMatch(t, []int64{5, 7}, values)
}

func TestCollector_SearchChartsSurviveRestart(t *testing.T) {
	tests := map[string]struct{ withSearch, withoutSearch []byte }{
		"Search": {
			withSearch:    readFile(t, "testdata/v2.2.3/stats-search.json"),
			withoutSearch: readFile(t, "testdata/v2.2.3/stats.json"),
		},
		"older Search engine": {
			withSearch:    []byte(`{"node_gets_total":4,"riak_search_vnodeq_mean":0.0,"riak_search_vnodeq_median":0}`),
			withoutSearch: []byte(`{"node_gets_total":4}`),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			response := test.withSearch
			c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(response) })
			engine := collecttest.NewChartEngine(t, c)
			collecttest.CollectPlan(t, c, engine)

			// More polls than the default expiry of a chart.
			response = test.withoutSearch
			for range 7 {
				for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
					_, removed := action.(chartengine.RemoveChartAction)
					assert.False(t, removed, "%+v", action)
				}
			}
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	const (
		noStats       = "the response has no Riak KV statistics"
		loginRejected = "Riak, or a proxy in front of it, rejected the login (HTTP 401 Unauthorized)"
		notFound      = "the server has no Riak KV statistics at the configured URL (HTTP 404 Not Found)"
		requiresHTTPS = "Riak requires HTTPS for this request (HTTP 426 Upgrade Required)"
	)

	tests := map[string]struct {
		handler    http.HandlerFunc
		wantErr    string
		wantPublic string
	}{
		"no statistics": {
			handler:    respond(`{}`),
			wantErr:    noStats,
			wantPublic: noStats,
		},
		"no charted statistics": {
			handler:    respond(`{"nodename":"riak@127.0.0.1","node_gets":1}`),
			wantErr:    noStats,
			wantPublic: noStats,
		},
		"login rejected": {
			handler:    respondStatus(http.StatusUnauthorized),
			wantErr:    loginRejected + ": GET '",
			wantPublic: loginRejected,
		},
		"not found": {
			handler:    respondStatus(http.StatusNotFound),
			wantErr:    notFound + ": GET '",
			wantPublic: notFound,
		},
		"HTTPS required": {
			handler:    respondStatus(http.StatusUpgradeRequired),
			wantErr:    requiresHTTPS + ": GET '",
			wantPublic: requiresHTTPS,
		},
		"other status": {
			handler: respondStatus(http.StatusServiceUnavailable),
			wantErr: "returned HTTP status code: 503",
		},
		"invalid JSON": {
			handler: respond("not JSON"),
			wantErr: "error on parsing response",
		},
		"connection refused": {
			wantErr: "error on HTTP request",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)
			err := c.Check(t.Context())
			assert.ErrorContains(t, err, test.wantErr)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)

			_, err = collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
			assert.Empty(t, c.MetricStore().Read().HostScopes())
		})
	}
}

func TestCollector_Recovery(t *testing.T) {
	response := `{"node_gets_total":7}`
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(response)) })
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"node_gets_total": 7}, got)

	response = "not JSON"
	_, err = collecttest.CollectScalarSeries(c)
	require.Error(t, err)

	response = `{"node_gets_total":0}`
	got, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"node_gets_total": 0}, got)
}

func TestCollector_CanceledRequest(t *testing.T) {
	c := newTestCollector(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected request after cancellation")
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

// newTestCollector returns a collector of a server with the given handler, or of a closed port without one.
func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	if handler == nil {
		srv.Close()
	} else {
		t.Cleanup(srv.Close)
	}
	c := New()
	c.URL = srv.URL + "/stats"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func respond(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
}

func respondStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

// splitUpdates returns the dimensions without a value and the values of the other ones.
func splitUpdates(plan chartengine.Plan) (gaps []string, values []int64) {
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			continue
		}
		for _, v := range update.Values {
			if v.IsEmpty {
				gaps = append(gaps, update.ChartID+"/"+v.Name)
			} else {
				values = append(values, v.Int64)
			}
		}
	}
	return gaps, values
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}
