// SPDX-License-Identifier: GPL-3.0-or-later

package tomcat

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

//go:embed testdata/config.json
var dataConfigJSON []byte

//go:embed testdata/config.yaml
var dataConfigYAML []byte

//go:embed testdata/server_status.xml
var dataServerStatus string

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8080" },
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
	c := newTestCollector(t, respond(dataServerStatus))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	want := map[string]float64{
		"jvm_memory_free": 144529816,
		"jvm_memory_used": 34776680,
	}
	for _, name := range []string{"http-nio-8080", "http-nio-8081"} {
		labels := fmt.Sprintf(`{connector_name=%q}`, name)
		want["connector_requests"+labels] = 4838
		want["connector_errors"+labels] = 24
		want["connector_processing_time"+labels] = 28326
		want["connector_bytes_received"+labels] = 0
		want["connector_bytes_sent"+labels] = 12174519
		want["connector_threads_busy"+labels] = 1
		want["connector_threads_idle"+labels] = 9
	}
	for name, pool := range map[string]struct {
		kind                 string
		committed, used, max float64
	}{
		"G1 Eden Space":                    {"Heap memory", 108003328, 23068672, -1},
		"G1 Old Gen":                       {"Heap memory", 66060288, 6175120, 1914699776},
		"G1 Survivor Space":                {"Heap memory", 5242880, 5040192, -1},
		"CodeHeap 'non-nmethods'":          {"Non-heap memory", 2555904, 1477888, 5840896},
		"CodeHeap 'non-profiled nmethods'": {"Non-heap memory", 4587520, 4536704, 122908672},
		"CodeHeap 'profiled nmethods'":     {"Non-heap memory", 13172736, 13132032, 122908672},
		"Compressed Class Space":           {"Non-heap memory", 1900544, 1712872, 1073741824},
		"Metaspace":                        {"Non-heap memory", 18939904, 18537336, -1},
	} {
		labels := fmt.Sprintf(`{mempool_name=%q,mempool_type=%q}`, name, pool.kind)
		want["jvm_memory_pool_committed"+labels] = pool.committed
		want["jvm_memory_pool_used"+labels] = pool.used
		want["jvm_memory_pool_max"+labels] = pool.max
	}
	assert.Equal(t, want, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_Errors(t *testing.T) {
	const (
		rejected     = "Tomcat rejected the login; check the username and password, and that the user is not locked"
		denied       = "Tomcat Manager denied access; check the addresses that it allows and the roles of the user"
		notFound     = "Tomcat Manager not found; check that it is installed and that the URL is correct"
		noConnectors = "the Tomcat status has no connectors"
		sameChartID  = "two Tomcat connectors have the same chart ID"
	)

	tests := map[string]struct {
		handler    http.HandlerFunc
		wantErr    string
		wantPublic string
	}{
		"login rejected": {
			handler:    respondStatus(http.StatusUnauthorized),
			wantErr:    rejected + ": GET '",
			wantPublic: rejected,
		},
		"access denied": {
			handler:    respondStatus(http.StatusForbidden),
			wantErr:    denied + ": GET '",
			wantPublic: denied,
		},
		"no Manager": {
			handler:    respondStatus(http.StatusNotFound),
			wantErr:    notFound + ": GET '",
			wantPublic: notFound,
		},
		"server error": {
			handler: respondStatus(http.StatusInternalServerError),
			wantErr: "returned HTTP status code: 500",
		},
		"HTML page": {
			handler: respond("<html><body>Welcome</body></html>"),
			wantErr: "error on parsing response",
		},
		"incomplete XML": {
			handler: respond("<status>"),
			wantErr: "error on parsing response",
		},
		"invalid counter": {
			handler: respond(`<status><connector name="a"><requestInfo requestCount="bad"/></connector></status>`),
			wantErr: "error on parsing response",
		},
		"no connectors": {
			handler:    respond("<status><jvm/></status>"),
			wantErr:    noConnectors,
			wantPublic: noConnectors,
		},
		"connectors with the same chart ID": {
			handler: respond(`<status>
				<connector name='"http-nio-/tmp/one.two.sock"'><requestInfo requestCount="1"/></connector>
				<connector name='"http-nio-/tmp/one_two.sock"'><requestInfo requestCount="3"/></connector>
			</status>`),
			wantErr:    sameChartID + `: "http-nio-/tmp/one.two.sock" and "http-nio-/tmp/one_two.sock"`,
			wantPublic: sameChartID,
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
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_StatusRequest(t *testing.T) {
	const username, password = "netdata", "test-password"

	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/base/manager/status?XML=true", r.URL.RequestURI())
		if user, pass, _ := r.BasicAuth(); user != username || pass != password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, dataServerStatus)
	})
	c.URL += "/base?other=true"
	assert.Error(t, c.Check(t.Context()))

	c.Username, c.Password = username, password
	assert.NoError(t, c.Check(t.Context()))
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

// newTestCollector returns a collector for a server with the handler. Without a handler, the server is down.
func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	if handler == nil {
		srv.Close()
	}

	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func respond(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, status) }
}

func respondStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}
