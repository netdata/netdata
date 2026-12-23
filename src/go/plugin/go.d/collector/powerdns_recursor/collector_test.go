// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns_recursor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8082" },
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
	tests := map[string]struct {
		fixture string
		want    map[string]float64
	}{
		"Recursor 4.3.1": {
			fixture: "testdata/v4.3.1/statistics.json",
			want: map[string]float64{
				"questions":             1,
				"tcp-questions":         1,
				"ipv6-questions":        1,
				"all-outqueries":        41,
				"tcp-outqueries":        1,
				"ipv6-outqueries":       1,
				"throttled-outqueries":  1,
				"answers0-1":            1,
				"answers1-10":           1,
				"answers10-100":         1,
				"answers100-1000":       1,
				"answers-slow":          1,
				"outgoing-timeouts":     1,
				"outgoing4-timeouts":    1,
				"outgoing6-timeouts":    1,
				"over-capacity-drops":   1,
				"query-pipe-full-drops": 1,
				"too-old-drops":         1,
				"truncated-drops":       1,
				"empty-queries":         1,
				"cache-hits":            1,
				"cache-misses":          1,
				"packetcache-hits":      1,
				"packetcache-misses":    1,
				"cache-entries":         171,
				"packetcache-entries":   1,
				"negcache-entries":      1,
			},
		},
		"Recursor 5.4.9": {
			fixture: "testdata/v5.4.9/statistics.json",
			want: map[string]float64{
				"questions":             121,
				"tcp-questions":         1,
				"ipv6-questions":        0,
				"all-outqueries":        53,
				"tcp-outqueries":        1,
				"ipv6-outqueries":       0,
				"throttled-outqueries":  0,
				"answers0-1":            1,
				"answers1-10":           0,
				"answers10-100":         3,
				"answers100-1000":       6,
				"answers-slow":          3,
				"outgoing-timeouts":     4,
				"outgoing4-timeouts":    4,
				"outgoing6-timeouts":    0,
				"over-capacity-drops":   0,
				"query-pipe-full-drops": 0,
				"too-old-drops":         0,
				"truncated-drops":       0,
				"empty-queries":         0,
				"cache-hits":            11,
				"cache-misses":          12,
				"packetcache-hits":      109,
				"packetcache-misses":    23,
				"cache-entries":         188,
				"packetcache-entries":   20,
				"negcache-entries":      4,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data := readFile(t, test.fixture)
			c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/api/v1/servers/localhost/statistics", r.URL.RequestURI())
				_, _ = w.Write(data)
			})

			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			want := make(map[string]float64, len(test.want))
			for statistic, value := range test.want {
				want[fmt.Sprintf(`statistics_%[1]s{measure_field="%[1]s"}`, statistic)] = value
			}
			assert.Equal(t, want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_URLWithPath(t *testing.T) {
	data := readFile(t, "testdata/v5.4.9/statistics.json")
	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/recursor/api/v1/servers/localhost/statistics", r.RequestURI)
		_, _ = w.Write(data)
	})
	c.URL += "/recursor/"
	assert.NoError(t, c.Check(t.Context()))
}

func TestCollector_Errors(t *testing.T) {
	const (
		noStatistics = "the response has no PowerDNS Recursor statistics"
		rejected     = "the server rejected the API key or the password (HTTP 401 Unauthorized)"
		notFound     = "the server has no PowerDNS Recursor statistics at the configured URL (HTTP 404 Not Found)"
	)

	tests := map[string]struct {
		handler    http.HandlerFunc
		wantErr    string
		wantPublic string
	}{
		"PowerDNS Authoritative Server": {
			handler:    respond(readFile(t, "testdata/authoritative/statistics.json")),
			wantErr:    noStatistics,
			wantPublic: noStatistics,
		},
		"no statistics": {
			handler:    respond([]byte(`[]`)),
			wantErr:    noStatistics,
			wantPublic: noStatistics,
		},
		"only one of the required statistics": {
			handler: respond([]byte(`[
				{"name":"questions","type":"StatisticItem","value":"9"},
				{"name":"over-capacity-drops","type":"StatisticItem","value":"0"}
			]`)),
			wantErr:    noStatistics,
			wantPublic: noStatistics,
		},
		"required statistics without usable values": {
			handler: respond([]byte(`[
				{"name":"tcp-questions","type":"StatisticItem","value":"7"},
				{"name":"over-capacity-drops","type":"StatisticItem","value":2},
				{"name":"over-capacity-drops","type":"StatisticItem","value":"1.5"},
				{"name":"over-capacity-drops","type":"MapStatisticItem","value":"5"}
			]`)),
			wantErr:    noStatistics,
			wantPublic: noStatistics,
		},
		"credentials rejected": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
			},
			wantErr:    rejected + ": GET '",
			wantPublic: rejected,
		},
		"unknown path": {
			handler:    http.NotFound,
			wantErr:    notFound + ": GET '",
			wantPublic: notFound,
		},
		"invalid JSON": {
			handler: respond([]byte("not JSON")),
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

func TestCollector_MissingStatistics(t *testing.T) {
	response := []byte(`[
		{"name":"tcp-questions","type":"StatisticItem","value":"17"},
		{"name":"over-capacity-drops","type":"StatisticItem","value":"0"},
		{"name":"cache-hits","type":"StatisticItem","value":"not a number"}
	]`)
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(response) })
	engine := collecttest.NewChartEngine(t, c)

	// The first poll already creates every chart, with gaps for the missing statistics.
	gaps, values := splitUpdates(collecttest.CollectPlan(t, c, engine))
	assert.Len(t, gaps, len(chartedStatistics)-2)
	assert.ElementsMatch(t, []int64{17, 0}, values)

	// A complete response fills the gaps of the same charts.
	response = readFile(t, "testdata/v5.4.9/statistics.json")
	plan := collecttest.CollectPlan(t, c, engine)
	for _, action := range plan.Actions {
		assert.IsType(t, chartengine.UpdateChartAction{}, action)
	}
	gaps, values = splitUpdates(plan)
	assert.Empty(t, gaps)
	assert.Len(t, values, len(chartedStatistics))
}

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
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func respond(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}
