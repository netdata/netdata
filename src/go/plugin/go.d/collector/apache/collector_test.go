// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataEventStatus, _           = os.ReadFile("testdata/simple-status-mpm-event.txt")
	dataEventExtendedStatus, _   = os.ReadFile("testdata/extended-status-mpm-event.txt")
	dataPreforkExtendedStatus, _ = os.ReadFile("testdata/extended-status-mpm-prefork.txt")
	dataLighttpdStatus, _        = os.ReadFile("testdata/lighttpd-status.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":            dataConfigJSON,
		"dataConfigYAML":            dataConfigYAML,
		"dataEventStatus":           dataEventStatus,
		"dataEventExtendedStatus":   dataEventExtendedStatus,
		"dataPreforkExtendedStatus": dataPreforkExtendedStatus,
		"dataLighttpdStatus":        dataLighttpdStatus,
	} {
		require.NotEmpty(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr bool
	}{
		"default config": {prepare: func(*Collector) {}},
		"no URL": {
			prepare: func(c *Collector) { c.URL = "" },
			wantErr: true,
		},
		"missing TLS CA file": {
			prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			test.prepare(c)

			err := c.Init(t.Context())

			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	assert.NotPanics(t, func() { c.Cleanup(context.Background()) })

	require.NoError(t, c.Init(t.Context()))
	assert.NotPanics(t, func() { c.Cleanup(context.Background()) })
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		status         []byte
		want           map[string]float64
		wantSlotStates map[string]float64 // the others are 0
	}{
		"event": {
			status: dataEventStatus,
			want: map[string]float64{
				"workers_busy":                1,
				"workers_idle":                74,
				"connections_total":           0,
				"async_connections_keepalive": 0,
				"async_connections_closing":   0,
				"async_connections_writing":   0,
			},
			wantSlotStates: map[string]float64{"waiting": 74, "sending": 1, "open": 325},
		},
		"event with open connections": {
			status: []byte("BusyWorkers: 2\nIdleWorkers: 3\nConnsTotal: 10\n" +
				"ConnsAsyncWriting: 1\nConnsAsyncKeepAlive: 6\nConnsAsyncClosing: 3\nScoreboard: RW___\n"),
			want: map[string]float64{
				"workers_busy":                2,
				"workers_idle":                3,
				"connections_total":           10,
				"async_connections_keepalive": 6,
				"async_connections_closing":   3,
				"async_connections_writing":   1,
			},
			wantSlotStates: map[string]float64{"waiting": 3, "reading": 1, "sending": 1},
		},
		"event with extended status": {
			status: dataEventExtendedStatus,
			want: map[string]float64{
				"workers_busy":                1,
				"workers_idle":                99,
				"connections_total":           0,
				"async_connections_keepalive": 0,
				"async_connections_closing":   0,
				"async_connections_writing":   0,
				"total_accesses":              9,
				"total_kilobytes":             12,
				"average_requests_per_second": 3515,
				"average_bytes_per_second":    4800000,
				"average_bytes_per_request":   136533000,
				"uptime_seconds":              256,
			},
			wantSlotStates: map[string]float64{"waiting": 99, "sending": 1, "open": 300},
		},
		"prefork with extended status": {
			status: dataPreforkExtendedStatus,
			want: map[string]float64{
				"workers_busy":                70,
				"workers_idle":                1037,
				"total_accesses":              120358784,
				"total_kilobytes":             4252382776,
				"average_requests_per_second": 16978100,
				"average_bytes_per_second":    614250000000,
				"average_bytes_per_request":   3617880000,
				"uptime_seconds":              708904,
			},
			wantSlotStates: map[string]float64{"waiting": 3, "open": 3},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, test.status)
			require.NoError(t, c.Check(t.Context()))

			for _, state := range workerSlotStates {
				test.want["scoreboard_"+state.name] = test.wantSlotStates[state.name]
			}
			assert.Equal(t, test.want, collectReadings(t, c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CollectErrors(t *testing.T) {
	respond := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
	}
	tests := map[string]struct {
		handler http.HandlerFunc // nil: nothing listens on the address
		wantErr string
	}{
		"connection refused": {wantErr: "error on HTTP request"},
		"HTTP error": {
			handler: http.NotFound,
			wantErr: "404",
		},
		"not a status page": {
			handler: respond("<html>\nstyle: none\n</html>"),
			wantErr: "no Apache status in the response",
		},
		"no valid values": {
			handler: respond("Uptime: -\nReqPerSec: NaN\nBytesPerSec: +Inf\nBytesPerReq: 1e300\n"),
			wantErr: "no Apache status in the response",
		},
		"status page of Lighttpd": {
			handler: respond(string(dataLighttpdStatus)),
			wantErr: "the status page of Lighttpd",
		},
		"truncated response": {
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "100")
				respond("BusyWorkers: 1\n")(w, r)
			},
			wantErr: "read server status",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(test.handler)
			t.Cleanup(srv.Close)
			if test.handler == nil {
				srv.Close()
			}
			c := New()
			c.URL = srv.URL + "/server-status?auto"
			require.NoError(t, c.Init(t.Context()))

			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

// newTestCollector returns a collector of a server that reports status, and a function that changes the report.
func newTestCollector(t *testing.T, status []byte) (c *Collector, setStatus func([]byte)) {
	t.Helper()
	var response atomic.Pointer[[]byte]
	response.Store(&status)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(*response.Load())
	}))
	t.Cleanup(srv.Close)

	c = New()
	c.URL = srv.URL + "/server-status?auto"
	require.NoError(t, c.Init(t.Context()))

	return c, func(status []byte) { response.Store(&status) }
}

// collectReadings runs a collection and returns its readings by metric name.
func collectReadings(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)

	readings := make(map[string]float64, len(series))
	for key, value := range series {
		name, _, _ := strings.Cut(key, "{")
		readings[name] = value
	}
	return readings
}
