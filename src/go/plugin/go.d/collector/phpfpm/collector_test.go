// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"context"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/fcgi"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t, New(), readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		configure func(*Collector)
		wantErr   bool
	}{
		"defaults":           {},
		"no target":          {configure: func(c *Collector) { c.URL = "" }, wantErr: true},
		"URL without scheme": {configure: func(c *Collector) { c.URL = "127.0.0.1:80/status" }, wantErr: true},
		"invalid TLS CA":     {configure: func(c *Collector) { c.TLSCA = "testdata/missing-ca" }, wantErr: true},
		"address without URL": {
			configure: func(c *Collector) { c.URL, c.Address = "", "127.0.0.1:9000" },
		},
		// A failed Init is never retried, and PHP-FPM can create its socket after Netdata starts.
		"socket that does not exist yet": {
			configure: func(c *Collector) { c.URL, c.Socket = "", "testdata/missing.sock" },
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
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	poolMetrics := func(requests float64) map[string]float64 {
		return map[string]float64{
			"active_processes":           1,
			"max_active_processes":       1,
			"idle_processes":             1,
			"requests_total":             requests,
			"max_children_reached_total": 0,
			"slow_requests_total":        0,
		}
	}
	tests := map[string]struct {
		query string
		page  []byte
		want  map[string]float64
		// The last request charts exist and show a gap when the page lists no idle process.
		wantRequestGaps bool
	}{
		"JSON": {
			query:           "?json",
			page:            readFile(t, "testdata/status.json"),
			want:            poolMetrics(21),
			wantRequestGaps: true,
		},
		"text": {
			page:            readFile(t, "testdata/status.txt"),
			want:            poolMetrics(19),
			wantRequestGaps: true,
		},
		"full JSON without idle processes": {
			query:           "?full&json",
			page:            readFile(t, "testdata/status-full-no-idle.json"),
			want:            poolMetrics(22),
			wantRequestGaps: true,
		},
		"full JSON": {
			query: "?full&json",
			page:  readFile(t, "testdata/status-full.json"),
			want:  fullJSONMetrics(),
		},
		"full text": {
			query: "?full",
			page:  readFile(t, "testdata/status-full.txt"),
			want: map[string]float64{
				"active_processes":                  1,
				"max_active_processes":              1,
				"idle_processes":                    1,
				"requests_total":                    20,
				"max_children_reached_total":        0,
				"slow_requests_total":               0,
				"request_duration_microseconds_min": 0, // the page has a negative duration
				"request_duration_microseconds_max": 536,
				"request_duration_microseconds_avg": 268,
				"request_cpu_percent_min":           0,
				"request_cpu_percent_max":           10,
				"request_cpu_percent_avg":           5,
				"request_memory_bytes_min":          2093045,
				"request_memory_bytes_max":          2097152,
				"request_memory_bytes_avg":          2095098,
			},
		},
		"fractional CPU": {
			query: "?full&json",
			page: []byte(`{
				"active processes":4,"max active processes":12,"idle processes":2,
				"accepted conn":412,"max children reached":6,"slow requests":7,
				"processes":[
					{"state":"Idle","request duration":7881,"last request cpu":2.9,"last request memory":2000},
					{"state":"Idle","request duration":8880,"last request cpu":5.9,"last request memory":3001}
				]
			}`),
			want: map[string]float64{
				"active_processes":                  4,
				"max_active_processes":              12,
				"idle_processes":                    2,
				"requests_total":                    412,
				"max_children_reached_total":        6,
				"slow_requests_total":               7,
				"request_duration_microseconds_min": 7881,
				"request_duration_microseconds_max": 8880,
				"request_duration_microseconds_avg": 8380,
				"request_cpu_percent_min":           2,
				"request_cpu_percent_max":           5,
				"request_cpu_percent_avg":           3,
				"request_memory_bytes_min":          2000,
				"request_memory_bytes_max":          3001,
				"request_memory_bytes_avg":          2500,
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newHTTPCollector(t, test.query, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(test.page)
			})

			require.NoError(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			values, gaps := readMetrics(c)
			assert.Equal(t, test.want, values)
			var wantGaps []string
			if test.wantRequestGaps {
				wantGaps = []string{
					"request_duration_microseconds_min",
					"request_duration_microseconds_max",
					"request_duration_microseconds_avg",
					"request_cpu_percent_min",
					"request_cpu_percent_max",
					"request_cpu_percent_avg",
					"request_memory_bytes_min",
					"request_memory_bytes_max",
					"request_memory_bytes_avg",
				}
			}
			assert.ElementsMatch(t, wantGaps, gaps)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

// An Init error is never retried, so a token file that appears after Netdata starts must fail Check instead.
func TestCollector_MissingBearerTokenFile(t *testing.T) {
	c := New()
	c.BearerTokenFile = filepath.Join(t.TempDir(), "token")

	require.NoError(t, c.Init(t.Context()))
	assert.ErrorContains(t, c.Check(t.Context()), "bearer token file")
}

// The collector uses the socket, else the address, else the URL.
func TestCollector_CollectFastCGI(t *testing.T) {
	page := readFile(t, "testdata/status-full.json")
	handler := func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); r.URL.Path != "/fpm-status" || !q.Has("json") || !q.Has("full") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(page)
	}
	const unused = "unused.invalid:1"

	tests := map[string]func(*Collector){
		"Unix socket": func(c *Collector) {
			c.Socket = serveFastCGI(t, "unix", handler)
			c.Address = unused
			c.URL = "http://" + unused
		},
		"TCP address": func(c *Collector) {
			c.Address = serveFastCGI(t, "tcp", handler)
			c.URL = "http://" + unused
		},
		"no timeout": func(c *Collector) {
			c.Address = serveFastCGI(t, "tcp", handler)
			c.Timeout = 0
		},
	}
	for name, configure := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			configure(c)
			c.FcgiPath = "/fpm-status"
			require.NoError(t, c.Init(t.Context()))

			require.NoError(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			values, gaps := readMetrics(c)
			assert.Equal(t, fullJSONMetrics(), values)
			assert.Empty(t, gaps)
		})
	}
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	respond := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
	}
	fastCGICollector := func(t *testing.T, network, address string) *Collector {
		c := New()
		if network == "unix" {
			c.Socket = address
		} else {
			c.Address = address
		}
		c.Timeout = confopt.Duration(100 * time.Millisecond)
		require.NoError(t, c.Init(t.Context()))
		return c
	}

	tests := map[string]struct {
		newCollector func(t *testing.T) *Collector
		wantErr      string // optional part of the error; the operator needs it to fix the job
	}{
		"invalid text":  {newCollector: func(t *testing.T) *Collector { return newHTTPCollector(t, "", respond("<html>")) }},
		"invalid JSON":  {newCollector: func(t *testing.T) *Collector { return newHTTPCollector(t, "?json", respond("{")) }},
		"empty page":    {newCollector: func(t *testing.T) *Collector { return newHTTPCollector(t, "", respond("")) }},
		"HTTP error":    {newCollector: func(t *testing.T) *Collector { return newHTTPCollector(t, "", http.NotFound) }},
		"cut text page": {newCollector: func(t *testing.T) *Collector { return newHTTPCollector(t, "", serveCutTextPage) }},
		"FastCGI without a status page": {
			newCollector: func(t *testing.T) *Collector {
				return fastCGICollector(t, "tcp", serveStatusPageNotFound(t))
			},
			wantErr: "404 Not Found",
		},
		"FastCGI without a status page, PHP-FPM logging off": {
			newCollector: func(t *testing.T) *Collector {
				return fastCGICollector(t, "tcp", serveFastCGI(t, "tcp", http.NotFound))
			},
			wantErr: "404 Not Found",
		},
		"FastCGI invalid JSON": {
			newCollector: func(t *testing.T) *Collector {
				return fastCGICollector(t, "tcp", serveFastCGI(t, "tcp", respond("{")))
			},
		},
		"FastCGI address that never answers": {
			newCollector: func(t *testing.T) *Collector {
				return fastCGICollector(t, "tcp", listen(t, "tcp").Addr().String())
			},
			wantErr: "i/o timeout",
		},
		"Unix socket that never answers": {
			newCollector: func(t *testing.T) *Collector {
				return fastCGICollector(t, "unix", listen(t, "unix").Addr().String())
			},
			wantErr: "i/o timeout",
		},
		"Unix socket that does not exist": {
			newCollector: func(t *testing.T) *Collector { return fastCGICollector(t, "unix", "testdata/missing.sock") },
			wantErr:      "no such file or directory",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := test.newCollector(t)

			err := c.Check(t.Context())
			require.Error(t, err)
			assert.ErrorContains(t, err, test.wantErr)

			_, err = collecttest.CollectScalarSeries(c)
			require.Error(t, err)
		})
	}
}

func TestCollector_CollectCanceled(t *testing.T) {
	tests := map[string]func(*Collector){
		"HTTP": func(c *Collector) { c.URL = "http://127.0.0.1:1/status" },
		"FastCGI": func(c *Collector) {
			c.Address = serveFastCGI(t, "tcp", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(readFile(t, "testdata/status.json"))
			})
		},
	}
	for name, configure := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			configure(c)
			require.NoError(t, c.Init(t.Context()))

			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, c.Collect(ctx), context.Canceled)
		})
	}
}

func fullJSONMetrics() map[string]float64 {
	return map[string]float64{
		"active_processes":                  1,
		"max_active_processes":              1,
		"idle_processes":                    1,
		"requests_total":                    22,
		"max_children_reached_total":        0,
		"slow_requests_total":               0,
		"request_duration_microseconds_min": 0, // the page has a negative duration
		"request_duration_microseconds_max": 919,
		"request_duration_microseconds_avg": 459,
		"request_cpu_percent_min":           0,
		"request_cpu_percent_max":           10,
		"request_cpu_percent_avg":           5,
		"request_memory_bytes_min":          2093045,
		"request_memory_bytes_max":          2097152,
		"request_memory_bytes_avg":          2095098,
	}
}

func newHTTPCollector(t *testing.T, query string, handler http.HandlerFunc) *Collector {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	c := New()
	c.URL = server.URL + "/status" + query
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

// serveCutTextPage closes the connection before the end of the page.
func serveCutTextPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Length", "1000")
	_, _ = w.Write([]byte("pool: www\naccepted conn: 20\n"))
}

func serveFastCGI(t *testing.T, network string, handler http.HandlerFunc) string {
	t.Helper()
	listener := listen(t, network)
	go func() { _ = fcgi.Serve(listener, handler) }()
	return listener.Addr().String()
}

// serveStatusPageNotFound answers with the bytes that PHP-FPM 8.4 sends for a path that is not its status page. With
// fastcgi.logging on, which is the default, a log message in an FCGI_STDERR record comes before the headers.
func serveStatusPageNotFound(t *testing.T) string {
	t.Helper()
	const response = "\x01\x07\x00\x01\x00\x16\x02\x00" + "Primary script unknown" + "\x00\x00" +
		"\x01\x06\x00\x01\x00\x51\x07\x00" +
		"Status: 404 Not Found\r\nContent-type: text/html; charset=UTF-8\r\n\r\nFile not found.\n" +
		"\x00\x00\x00\x00\x00\x00\x00" +
		"\x01\x03\x00\x01\x00\x08\x00\x00" + "\x00\x00\x00\x00\x00\x00\x00\x00"

	listener := listen(t, "tcp")
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte(response))
			// Closing with unread request data would reset the connection.
			_ = conn.(*net.TCPConn).CloseWrite()
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()
		}
	}()
	return listener.Addr().String()
}

func listen(t *testing.T, network string) net.Listener {
	t.Helper()
	address := "127.0.0.1:0"
	if network == "unix" {
		// t.TempDir can exceed the maximum length of a socket path.
		dir, err := os.MkdirTemp("", "phpfpm")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		address = filepath.Join(dir, "fpm.sock")
	}
	listener, err := net.Listen(network, address)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

// readMetrics returns the collected values and the names of the metrics without one.
func readMetrics(c *Collector) (values map[string]float64, gaps []string) {
	values = make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
		if math.IsNaN(value) {
			gaps = append(gaps, name)
		} else {
			values[name] = value
		}
	})
	return values, gaps
}
