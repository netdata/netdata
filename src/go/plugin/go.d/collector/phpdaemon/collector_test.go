// SPDX-License-Identifier: GPL-3.0-or-later

package phpdaemon

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

const uptimeSeries = `uptime_seconds{measure_field="seconds"}`

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := []byte(readFile(t, "testdata/config.json"))
	configYAML := []byte(readFile(t, "testdata/config.yaml"))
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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8509/FullStatus" },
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

func TestCollector_Collect(t *testing.T) {
	c := newTestCollector(t, respond(readFile(t, "testdata/fullstatus.json")))
	require.NoError(t, c.Check(t.Context()))

	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"workers_alive":       250, // The page says 350: it counts 100 restarting workers twice.
		"workers_shutdown":    500,
		"workers_idle":        50,
		"workers_busy":        200,
		"workers_preinit":     20,
		"workers_init":        20,
		"workers_initialized": 10,
		uptimeSeries:          15765,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_Uptime(t *testing.T) {
	gap := math.NaN()

	tests := map[string]struct {
		check   string
		collect []string
		want    []float64 // Nothing when the job has no uptime chart.
	}{
		"zero is a value": {
			check:   `{"idle": 3, "busy": 1, "uptime": 0}`,
			collect: []string{`{"idle": 3, "busy": 1, "uptime": 0}`, `{"idle": 3, "busy": 1, "uptime": 1}`},
			want:    []float64{0, 1},
		},
		"later response without uptime": {
			check: `{"idle": 3, "busy": 1, "uptime": 10}`,
			collect: []string{
				`{"idle": 3, "busy": 1}`,
				`{"idle": 3, "busy": 1, "uptime": null}`,
				`{"idle": 3, "busy": 1, "uptime": 13}`,
			},
			want: []float64{gap, gap, 13},
		},
		"first response without uptime": {
			check:   `{"idle": 3, "busy": 1}`,
			collect: []string{`{"idle": 3, "busy": 1, "uptime": 11}`, `{"idle": 3, "busy": 1, "uptime": 12}`},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, respond(append([]string{test.check}, test.collect...)...))
			require.NoError(t, c.Check(t.Context()))

			var got []float64
			for range test.collect {
				series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
				require.NoError(t, err)
				if uptime, ok := series[uptimeSeries]; ok {
					got = append(got, uptime)
				}
			}
			require.Len(t, got, len(test.want))
			assert.InDeltaSlice(t, test.want, got, 0)
		})
	}
}

func TestCollector_FailedResponseDoesNotDecideUptime(t *testing.T) {
	tests := map[string]string{
		"empty page":          "",
		"not a worker status": `{"status": "ok"}`,
	}

	for name, page := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, respond(page, `{"idle": 3, "busy": 1, "uptime": 11}`))
			require.Error(t, c.Check(t.Context()))

			got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			assert.Contains(t, got, uptimeSeries)
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	tests := map[string]struct {
		handler http.HandlerFunc
		wantErr string
	}{
		"HTTP error": {
			handler: http.NotFound,
			wantErr: "404",
		},
		"not JSON": {
			handler: respond("<html></html>"),
			wantErr: "error on parsing response",
		},
		"wrong type": {
			handler: respond(`{"idle": "busy"}`),
			wantErr: "error on parsing response",
		},
		"not a worker status": {
			handler: respond(`{"status": "ok"}`),
			wantErr: "not a phpDaemon status",
		},
		"no busy workers field": {
			handler: respond(`{"idle": 3}`),
			wantErr: "not a phpDaemon status",
		},
		"no response": {
			handler: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
			wantErr: "EOF",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)
			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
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

func readFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return string(data)
}

// respond serves the pages one by one, and then repeats the last one.
func respond(pages ...string) http.HandlerFunc {
	var requests atomic.Int32
	return func(w http.ResponseWriter, _ *http.Request) {
		i := min(int(requests.Add(1)), len(pages)) - 1
		_, _ = w.Write([]byte(pages[i]))
	}
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
