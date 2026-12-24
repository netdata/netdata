// SPDX-License-Identifier: GPL-3.0-or-later

package lighttpd

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := readFile(t, "testdata/config.json")
	configYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, &Collector{}, configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		configure func(*Collector)
		wantErr   bool
	}{
		"defaults": {},
		"empty URL": {
			configure: func(c *Collector) { c.URL = "" },
			wantErr:   true,
		},
		"missing auto query": {
			configure: func(c *Collector) { c.URL = "http://127.0.0.1/server-status" },
			wantErr:   true,
		},
		"missing CA": {
			configure: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr:   true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.configure != nil {
				test.configure(c)
			}
			err := c.Init(t.Context())
			if test.wantErr {
				assert.Error(t, err)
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

func TestCollector_ChartTemplate(t *testing.T) {
	c := New()
	template := c.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), template, nil)
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		report string
		want   map[string]float64
	}{
		"status page": {
			report: string(readFile(t, "testdata/status.txt")),
			want: map[string]float64{
				"total_accesses":            12,
				"total_kilobytes":           4,
				"uptime_seconds":            11,
				"servers_idle":              125,
				"servers_busy":              3,
				"scoreboard_waiting":        125,
				"scoreboard_open":           0,
				"scoreboard_close":          0,
				"scoreboard_hard_error":     0,
				"scoreboard_keepalive":      1,
				"scoreboard_read":           1,
				"scoreboard_read_post":      0,
				"scoreboard_write":          0,
				"scoreboard_handle_request": 1,
				"scoreboard_request_start":  0,
				"scoreboard_request_end":    0,
				"scoreboard_response_start": 0,
				"scoreboard_response_end":   0,
			},
		},
		"long scoreboard with every state": {
			report: "Total Accesses: 0\nTotal kBytes: 0\nUptime: 0\nBusyServers: 78\n" +
				"Scoreboard: .CCEEEkkkkrrrrrRRRRRRWWWWWWWhhhhhhhhqqqqqqqqqQQQQQQQQQQsssssssssssSSSSSSSSSSSS" +
				strings.Repeat("_", bufio.MaxScanTokenSize) + "\nIdleServers: 65536\n",
			want: map[string]float64{
				"total_accesses":            0,
				"total_kilobytes":           0,
				"uptime_seconds":            0,
				"servers_idle":              65536,
				"servers_busy":              78,
				"scoreboard_waiting":        bufio.MaxScanTokenSize,
				"scoreboard_open":           1,
				"scoreboard_close":          2,
				"scoreboard_hard_error":     3,
				"scoreboard_keepalive":      4,
				"scoreboard_read":           5,
				"scoreboard_read_post":      6,
				"scoreboard_write":          7,
				"scoreboard_handle_request": 8,
				"scoreboard_request_start":  9,
				"scoreboard_request_end":    10,
				"scoreboard_response_start": 11,
				"scoreboard_response_end":   12,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, respond(test.report))
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			got := make(map[string]float64)
			for key, value := range series {
				name, _, _ := strings.Cut(key, "{")
				got[name] = value
			}
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	tests := map[string]struct {
		handler http.HandlerFunc
		wantErr string
	}{
		"connection refused": {wantErr: "error on HTTP request"},
		"not found": {
			handler: http.NotFound,
			wantErr: "404",
		},
		"invalid data": {
			handler: respond("hello and goodbye"),
			wantErr: "no Lighttpd metrics",
		},
		"Apache status": {
			handler: respond(string(readFile(t, "testdata/apache-status.txt"))),
			wantErr: "Apache",
		},
		"malformed number after valid data": {
			handler: respond("BusyServers: 2\nTotal Accesses: invalid\n"),
			wantErr: "invalid integer for Total Accesses",
		},
		"truncated report": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "100")
				_, _ = io.WriteString(w, "Uptime: 11\n")
			},
			wantErr: "read server status",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)
			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantErr)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_Cancellation(t *testing.T) {
	c := newTestCollector(t, respond("Uptime: 1\n"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)

	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

// Missing fields remain gaps from the first poll through recovery, even past the default chart expiry.
func TestCollector_PartialStatus(t *testing.T) {
	full := readFile(t, "testdata/status.txt")
	var partial atomic.Bool
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		if partial.Load() {
			_, _ = io.WriteString(w, "BusyServers: 0\n")
			return
		}
		_, _ = w.Write(full)
	})
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	partial.Store(true)
	var gaps []string
	for i := range 12 {
		plan := collecttest.CollectPlan(t, c, engine)
		var missing []string
		var present []string
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				assert.Zero(t, i)
				assert.Empty(t, a.Labels)
			case chartengine.UpdateChartAction:
				for _, v := range a.Values {
					if v.IsEmpty {
						missing = append(missing, a.ChartID+"/"+v.Name)
					} else {
						present = append(present, v.Name)
						assert.Zero(t, v.Int64, v.Name)
					}
				}
			}
		}
		assert.Equal(t, []string{"busy"}, present)
		if i == 0 {
			require.NotEmpty(t, missing)
			gaps = missing
		}
		assert.ElementsMatch(t, gaps, missing)
	}

	partial.Store(false)
	var recovered []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		require.True(t, ok, "unexpected chart change %T", action)
		for _, v := range update.Values {
			assert.False(t, v.IsEmpty, v.Name)
			if v.Name != "busy" {
				recovered = append(recovered, update.ChartID+"/"+v.Name)
			}
		}
	}
	assert.ElementsMatch(t, gaps, recovered)
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	if handler == nil {
		srv.Close()
	}

	c := New()
	c.URL = srv.URL + "/server-status?auto"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func respond(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}
