// SPDX-License-Identifier: GPL-3.0-or-later

package tengine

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

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// counters is a row of the status page without its key. The value of every counter is its position.
const counters = "1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29"

var wantCounters = map[string]float64{
	"bytes_in":                 1,
	"bytes_out":                2,
	"conn_total":               3,
	"req_total":                4,
	"http_2xx":                 5,
	"http_3xx":                 6,
	"http_4xx":                 7,
	"http_5xx":                 8,
	"http_other_status":        9,
	"rt":                       10,
	"ups_req":                  11,
	"ups_rt":                   12,
	"ups_tries":                13,
	"http_200":                 14,
	"http_206":                 15,
	"http_302":                 16,
	"http_304":                 17,
	"http_403":                 18,
	"http_404":                 19,
	"http_416":                 20,
	"http_499":                 21,
	"http_500":                 22,
	"http_502":                 23,
	"http_503":                 24,
	"http_504":                 25,
	"http_508":                 26,
	"http_other_detail_status": 27,
	"http_ups_4xx":             28,
	"http_ups_5xx":             29,
}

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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8080/us" },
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
	tests := map[string]struct {
		page string
		want map[string]float64
	}{
		"several rows": {
			page: readFile(t, "testdata/status.txt"),
			want: map[string]float64{
				"bytes_in":                 5944,
				"bytes_out":                20483,
				"conn_total":               354,
				"req_total":                1672,
				"http_2xx":                 1536,
				"http_3xx":                 50,
				"http_4xx":                 80,
				"http_5xx":                 1,
				"http_other_status":        0,
				"rt":                       1339,
				"ups_req":                  268,
				"ups_rt":                   644,
				"ups_tries":                268,
				"http_200":                 1536,
				"http_206":                 0,
				"http_302":                 43,
				"http_304":                 0,
				"http_403":                 1,
				"http_404":                 75,
				"http_416":                 0,
				"http_499":                 0,
				"http_500":                 0,
				"http_502":                 1,
				"http_503":                 0,
				"http_504":                 0,
				"http_508":                 0,
				"http_other_detail_status": 11,
				"http_ups_4xx":             26,
				"http_ups_5xx":             1,
			},
		},
		"key without commas": {
			page: "example.org," + counters + "\n",
			want: wantCounters,
		},
		"key with commas": {
			page: "example.org,127.0.0.1:80," + counters + "\n",
			want: wantCounters,
		},
		"empty key": {
			page: "," + counters + "\n",
			want: wantCounters,
		},
		// Keys often contain $host, which the client chooses.
		"key that is a number": {
			page: "80," + counters + "\n",
			want: wantCounters,
		},
		"key that starts with a number": {
			page: "80,127.0.0.1:80," + counters + "\n",
			want: wantCounters,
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

func TestCollector_Errors(t *testing.T) {
	const (
		noRequests = "the status page is empty: Tengine has not counted any request yet"
		notReqstat = "the response is not a Tengine request status page in the default format"
	)
	status := strings.TrimSpace(readFile(t, "testdata/status.txt"))

	tests := map[string]struct {
		handler    http.HandlerFunc
		wantErr    string
		wantPublic string
	}{
		"HTTP error": {
			handler: http.NotFound,
			wantErr: "404",
		},
		"empty page": {
			handler:    respond(""),
			wantErr:    noRequests,
			wantPublic: noRequests,
		},
		"another page": {
			handler:    respond("<!DOCTYPE html>\n<html></html>\n"),
			wantErr:    notReqstat + ": line 1",
			wantPublic: notReqstat,
		},
		"another page with a long first line": {
			handler:    respond("<!DOCTYPE html>" + strings.Repeat(" ", bufio.MaxScanTokenSize)),
			wantErr:    notReqstat + ": line 1",
			wantPublic: notReqstat,
		},
		"too few counters": {
			handler:    respond("example.org,1,2,3\n"),
			wantErr:    notReqstat + ": line 1",
			wantPublic: notReqstat,
		},
		"added indicator": {
			handler:    respond(status + ",1\n"),
			wantErr:    notReqstat + ": line 3",
			wantPublic: notReqstat,
		},
		"key that ends with a number after a comma": {
			handler:    respond("example.org,80," + counters + "\n"),
			wantErr:    notReqstat + ": line 1",
			wantPublic: notReqstat,
		},
		"added indicator after a key that is a number": {
			handler:    respond("80," + counters + ",30\n"),
			wantErr:    notReqstat + ": line 1",
			wantPublic: notReqstat,
		},
		"no key": {
			handler:    respond(counters + "\n"),
			wantErr:    notReqstat + ": line 1",
			wantPublic: notReqstat,
		},
		"counter that is not a number": {
			handler:    respond(strings.Replace(status, "1594,2181", "1594,invalid", 1)),
			wantErr:    notReqstat + ": line 1",
			wantPublic: notReqstat,
		},
		"incomplete response": {
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "1000")
				respond(status+"\n")(w, r)
			},
			wantErr: "read status page: unexpected EOF",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)

			err := c.Check(t.Context())
			require.ErrorContains(t, err, test.wantErr)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)

			_, err = collecttest.CollectScalarSeries(c)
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
	c.URL = srv.URL + "/us"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
