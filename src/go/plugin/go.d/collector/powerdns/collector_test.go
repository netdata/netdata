// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns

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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8081" },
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
		"PowerDNS 4.3.0": {
			fixture: "testdata/v4.3.0/statistics.json",
			want: map[string]float64{
				"udp-queries":      1,
				"tcp-queries":      1,
				"udp-answers":      1,
				"tcp-answers":      1,
				"query-cache-hit":  1,
				"query-cache-miss": 1,
				"packetcache-hit":  1,
				"packetcache-miss": 1,
				"query-cache-size": 1,
				"packetcache-size": 1,
				"key-cache-size":   1,
				"meta-cache-size":  1,
				"latency":          1,
			},
		},
		"PowerDNS 5.1.8": {
			fixture: "testdata/v5.1.8/statistics.json",
			want: map[string]float64{
				"udp-queries":      1979,
				"tcp-queries":      85,
				"udp-answers":      1973,
				"tcp-answers":      83,
				"query-cache-hit":  464,
				"query-cache-miss": 15,
				"packetcache-hit":  1913,
				"packetcache-miss": 145,
				"query-cache-size": 18,
				"packetcache-size": 143,
				"key-cache-size":   3,
				"meta-cache-size":  3,
				"latency":          32,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data := readFile(t, test.fixture)
			c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/api/v1/servers/localhost/statistics?includerings=false", r.URL.RequestURI())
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

func TestCollector_URLWithPathAndQuery(t *testing.T) {
	data := readFile(t, "testdata/v5.1.8/statistics.json")
	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
		// The query of the URL stays as it is written.
		assert.Equal(t, "/pdns/api/v1/servers/localhost/statistics?token=a%20b;c&includerings=false", r.RequestURI)
		_, _ = w.Write(data)
	})
	c.URL += "/pdns/?token=a%20b;c"
	assert.NoError(t, c.Check(t.Context()))
}

func TestCollector_Errors(t *testing.T) {
	const (
		isRecursor   = "the server is PowerDNS Recursor, not PowerDNS Authoritative Server"
		noStatistics = "the response has no PowerDNS Authoritative Server statistics"
		rejected     = "PowerDNS rejected the API key, or a proxy in front of it rejected the login (HTTP 401 Unauthorized)"
		notFound     = "the server has no PowerDNS statistics at the configured URL (HTTP 404 Not Found)"
	)

	tests := map[string]struct {
		handler    http.HandlerFunc
		wantErr    string
		wantPublic string
	}{
		"PowerDNS Recursor": {
			handler:    respond(readFile(t, "testdata/recursor/statistics.json")),
			wantErr:    isRecursor,
			wantPublic: isRecursor,
		},
		"Recursor statistic after a charted one": {
			handler: respond([]byte(`[
				{"name":"latency","type":"StatisticItem","value":"35"},
				{"name":"tcp-questions","type":"StatisticItem","value":"0"}
			]`)),
			wantErr:    isRecursor,
			wantPublic: isRecursor,
		},
		"no statistics": {
			handler:    respond([]byte(`[]`)),
			wantErr:    noStatistics,
			wantPublic: noStatistics,
		},
		"no charted statistics": {
			handler:    respond([]byte(`[{"name":"uptime","type":"StatisticItem","value":"83"}]`)),
			wantErr:    noStatistics,
			wantPublic: noStatistics,
		},
		"no usable values": {
			handler: respond([]byte(`[
				{"name":"latency","type":"StatisticItem","value":"1.5"},
				{"name":"udp-queries","type":"StatisticItem","value":12},
				{"name":"query-cache-hit","type":"MapStatisticItem","value":"10"}
			]`)),
			wantErr:    noStatistics,
			wantPublic: noStatistics,
		},
		"API key rejected": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
			},
			wantErr:    rejected + ": GET '",
			wantPublic: rejected,
		},
		"API disabled": {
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
		{"name":"latency","type":"StatisticItem","value":"17"},
		{"name":"tcp-queries","type":"StatisticItem","value":"0"},
		{"name":"udp-queries","type":"StatisticItem","value":"not a number"}
	]`)
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(response) })
	engine := collecttest.NewChartEngine(t, c)

	// The first poll already creates every chart, with gaps for the missing statistics.
	gaps, values := splitUpdates(collecttest.CollectPlan(t, c, engine))
	assert.Len(t, gaps, len(chartedStatistics)-2)
	assert.ElementsMatch(t, []int64{17, 0}, values)

	// A complete response fills the gaps of the same charts.
	response = readFile(t, "testdata/v5.1.8/statistics.json")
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
