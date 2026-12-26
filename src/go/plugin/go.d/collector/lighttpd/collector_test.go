// SPDX-License-Identifier: GPL-3.0-or-later

package lighttpd

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8080/server-status?auto" },
			wantErr: "config validation: the URL cannot be parsed",
		},
		"URL of the page for browsers": {
			prepare: func(c *Collector) { c.URL = "http://127.0.0.1/server-status" },
			wantErr: "config validation: 'url' must end with '?auto'",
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
	tests := map[string]struct {
		page string
		want map[string]float64
	}{
		"status page": {
			page: readFile(t, "testdata/status.txt"),
			want: map[string]float64{
				"total_accesses":            12,
				"total_kilobytes":           4,
				"uptime_seconds":            11,
				"servers_busy":              3,
				"servers_idle":              125,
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
		"every state and more slots than a scanner reads by default": {
			page: "Total Accesses: 1000\nTotal kBytes: 2000\nUptime: 3000\nBusyServers: 91\nIdleServers: 65536\n" +
				"Scoreboard: .CCEEEkkkkrrrrrRRRRRRWWWWWWWhhhhhhhhqqqqqqqqqQQQQQQQQQQsssssssssssSSSSSSSSSSSS" +
				strings.Repeat("_", bufio.MaxScanTokenSize) + "\n",
			want: map[string]float64{
				"total_accesses":            1000,
				"total_kilobytes":           2000,
				"uptime_seconds":            3000,
				"servers_busy":              91,
				"servers_idle":              65536,
				"scoreboard_waiting":        65536,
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
			c := newTestCollector(t, respond(test.page))
			require.NoError(t, c.Check(t.Context()))

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CollectWithoutIdleServersAndScoreboard(t *testing.T) {
	c := newTestCollector(t, respond("Total Accesses: 12\nTotal kBytes: 4\nUptime: 11\nBusyServers: 3\n"))
	require.NoError(t, c.Check(t.Context()))

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"total_accesses":  12,
		"total_kilobytes": 4,
		"uptime_seconds":  11,
		"servers_busy":    3,
	}, got)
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
		"empty page": {
			handler: respond(""),
			wantErr: "no Lighttpd status in the response",
		},
		"another page": {
			handler: respond("<!DOCTYPE html>\n<html></html>\n"),
			wantErr: "no Lighttpd status in the response",
		},
		"status page of Apache": {
			handler: respond(readFile(t, "testdata/apache-status.txt")),
			wantErr: "found 'BusyWorkers': this is the status page of Apache, not Lighttpd",
		},
		"value that is not a number": {
			handler: respond("Total Accesses: 12\nTotal kBytes: invalid\n"),
			wantErr: "the value of 'Total kBytes' is not a number",
		},
		"incomplete response": {
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "1000")
				respond("Total Accesses: 12\n")(w, r)
			},
			wantErr: "read server status: unexpected EOF",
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

func respond(page string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(page)) }
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL + "/server-status?auto"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
