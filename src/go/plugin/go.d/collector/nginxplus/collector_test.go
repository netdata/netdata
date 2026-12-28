// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		configure func(*Collector)
		wantErr   string
	}{
		"defaults": {
			configure: func(*Collector) {},
		},
		"missing URL": {
			configure: func(c *Collector) { c.URL = "" },
			wantErr:   "config validation: 'url' not set",
		},
		"URL without a scheme": {
			configure: func(c *Collector) { c.URL = "127.0.0.1:8080" },
			wantErr:   "config validation: ",
		},
		"unreadable CA": {
			configure: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr:   "init HTTP client: ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			tc.configure(c)

			err := c.Init(t.Context())

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_ClientOptions(t *testing.T) {
	for name, tc := range map[string]struct {
		configure func(c *Collector, serverURL string)
		handler   func(api http.Handler) http.HandlerFunc
		wantErr   string
	}{
		"force_http2": {
			configure: func(c *Collector, serverURL string) { c.URL, c.ForceHTTP2 = serverURL, true },
			handler: func(api http.Handler) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.ProtoMajor != 2 {
						w.WriteHeader(http.StatusHTTPVersionNotSupported)
						return
					}
					api.ServeHTTP(w, r)
				}
			},
		},
		"not_follow_redirects": {
			configure: func(c *Collector, serverURL string) { c.URL, c.NotFollowRedirect = serverURL, true },
			handler: func(api http.Handler) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if target, ok := strings.CutPrefix(r.URL.Path, "/target"); ok {
						r.URL.Path = target
						api.ServeHTTP(w, r)
						return
					}
					http.Redirect(w, r, "/target"+r.URL.Path, http.StatusFound)
				}
			},
			wantErr: "redirect",
		},
		"proxy_url": {
			configure: func(c *Collector, serverURL string) { c.URL, c.ProxyURL = "http://nginx.example.com", serverURL },
			handler: func(api http.Handler) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Host != "nginx.example.com" {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					api.ServeHTTP(w, r)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, api := newTestCollector(t)
			srv := httptest.NewUnstartedServer(tc.handler(api))
			srv.Config.Protocols = new(http.Protocols)
			srv.Config.Protocols.SetHTTP1(true)
			srv.Config.Protocols.SetUnencryptedHTTP2(true)
			srv.Start()
			t.Cleanup(srv.Close)
			tc.configure(c, srv.URL)
			require.NoError(t, c.Init(t.Context()))

			err := c.Check(t.Context())

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCollector_CleanupBeforeInit(t *testing.T) {
	assert.NotPanics(t, func() { New().Cleanup(t.Context()) })
}

func TestCollector_Check(t *testing.T) {
	c, _ := newTestCollector(t)

	require.NoError(t, c.Check(t.Context()))

	assert.Empty(t, samples(c))
}

func TestCollector_CheckFails(t *testing.T) {
	for name, tc := range map[string]struct {
		responses map[string]string
		wantErr   string
	}{
		"not JSON": {
			responses: map[string]string{"/api/": "<html>"},
			wantErr:   "error on parsing response",
		},
		"no API versions": {
			responses: map[string]string{"/api/": "[]"},
			wantErr:   "returned no API versions",
		},
		"HTTP endpoints not listed": {
			responses: map[string]string{"/api/8/http": ""},
			wantErr:   "/api/8/http' returned HTTP status code: 404",
		},
		"no endpoints with metrics": {
			responses: map[string]string{"/api/8": `["slabs"]`},
			wantErr:   "no metrics collected",
		},
		"all endpoints fail": {
			responses: map[string]string{
				"/api/8":             `["nginx","connections"]`,
				"/api/8/nginx":       "",
				"/api/8/connections": "<html>",
			},
			wantErr: "no metrics collected",
		},
		"no entities": {
			responses: map[string]string{"/api/8": `["resolvers"]`, "/api/8/resolvers": "{}"},
			wantErr:   "no metrics collected",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, api := newTestCollector(t)
			for path, body := range tc.responses {
				api.set(path, body)
			}

			require.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
		})
	}
}

func TestCollector_CheckExplainsStatusCode(t *testing.T) {
	for code, wantPublic := range map[int]string{
		http.StatusUnauthorized: "NGINX rejected the login",
		http.StatusForbidden:    "NGINX denied access to the API",
		http.StatusNotFound:     "NGINX Plus API not found",
		http.StatusBadGateway:   "",
	} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(code)
			}))
			defer srv.Close()
			c := New()
			c.URL = srv.URL
			require.NoError(t, c.Init(t.Context()))
			defer c.Cleanup(t.Context())

			err := c.Check(t.Context())

			require.ErrorContains(t, err, fmt.Sprintf("GET '%s/api/' returned HTTP status code: %d", srv.URL, code))
			public, ok := dyncfg.PublicMessage(err)
			assert.Equal(t, wantPublic != "", ok)
			assert.Contains(t, public, wantPublic)
			assert.NotContains(t, public, srv.URL)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c, _ := newTestCollector(t)
	require.NoError(t, c.Check(t.Context()))

	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assert.Equal(t, map[string][]float64{
		"connections_accepted":                      {6079},
		"connections_active":                        {1},
		"connections_dropped":                       {0},
		"connections_idle":                          {8},
		"http_cache_bypassed_bytes":                 {67035},
		"http_cache_bypassed_responses":             {109},
		"http_cache_served_bytes":                   {0},
		"http_cache_served_responses":               {0},
		"http_cache_size":                           {0},
		"http_cache_state_cold":                     {0},
		"http_cache_state_warm":                     {1},
		"http_cache_written_bytes":                  {0},
		"http_cache_written_responses":              {0},
		"http_location_zone_bytes_received":         {0, 1854427},
		"http_location_zone_bytes_sent":             {0, 4668778},
		"http_location_zone_requests":               {0, 9188},
		"http_location_zone_requests_discarded":     {0, 0},
		"http_location_zone_responses_1xx":          {0, 0},
		"http_location_zone_responses_2xx":          {0, 9187},
		"http_location_zone_responses_3xx":          {0, 0},
		"http_location_zone_responses_4xx":          {0, 1},
		"http_location_zone_responses_5xx":          {0, 0},
		"http_requests_current":                     {1},
		"http_requests_total":                       {8363},
		"http_server_zone_bytes_received":           {1773834},
		"http_server_zone_bytes_sent":               {4585734},
		"http_server_zone_requests":                 {8962},
		"http_server_zone_requests_discarded":       {0},
		"http_server_zone_requests_processing":      {1},
		"http_server_zone_responses_1xx":            {0},
		"http_server_zone_responses_2xx":            {8960},
		"http_server_zone_responses_3xx":            {0},
		"http_server_zone_responses_4xx":            {1},
		"http_server_zone_responses_5xx":            {0},
		"http_upstream_keepalive":                   {0},
		"http_upstream_peers":                       {2},
		"http_upstream_server_active":               {0, 0},
		"http_upstream_server_bytes_received":       {0, 86496},
		"http_upstream_server_bytes_sent":           {0, 9180},
		"http_upstream_server_downtime":             {0, 1020},
		"http_upstream_server_header_time":          {0, 1},
		"http_upstream_server_requests":             {26, 102},
		"http_upstream_server_response_time":        {0, 1},
		"http_upstream_server_responses_1xx":        {0, 0},
		"http_upstream_server_responses_2xx":        {0, 102},
		"http_upstream_server_responses_3xx":        {0, 0},
		"http_upstream_server_responses_4xx":        {0, 0},
		"http_upstream_server_responses_5xx":        {0, 0},
		"http_upstream_server_state_checking":       {0, 0},
		"http_upstream_server_state_down":           {0, 0},
		"http_upstream_server_state_draining":       {0, 0},
		"http_upstream_server_state_unavail":        {0, 1},
		"http_upstream_server_state_unhealthy":      {0, 0},
		"http_upstream_server_state_up":             {0, 1},
		"http_upstream_zombies":                     {0},
		"nginx_uptime":                              {18},
		"resolver_zone_requests_addr":               {0, 0},
		"resolver_zone_requests_name":               {0, 638797},
		"resolver_zone_requests_srv":                {0, 2939408},
		"resolver_zone_responses_formerr":           {0, 0},
		"resolver_zone_responses_noerror":           {0, 433136},
		"resolver_zone_responses_notimp":            {0, 0},
		"resolver_zone_responses_nxdomain":          {40022, 2939404},
		"resolver_zone_responses_refused":           {0, 165639},
		"resolver_zone_responses_servfail":          {0, 0},
		"resolver_zone_responses_timedout":          {0, 4},
		"resolver_zone_responses_unknown":           {0, 0},
		"ssl_handshake_timeout":                     {4},
		"ssl_handshakes":                            {15804607},
		"ssl_handshakes_failed":                     {37862},
		"ssl_no_common_cipher":                      {24},
		"ssl_no_common_protocol":                    {16648},
		"ssl_peer_rejected_cert":                    {0},
		"ssl_session_reuses":                        {13096060},
		"ssl_verify_failures_expired_cert":          {0},
		"ssl_verify_failures_hostname_mismatch":     {0},
		"ssl_verify_failures_no_cert":               {0},
		"ssl_verify_failures_other":                 {0},
		"ssl_verify_failures_revoked_cert":          {0},
		"stream_server_zone_bytes_received":         {0},
		"stream_server_zone_bytes_sent":             {0},
		"stream_server_zone_connections":            {0},
		"stream_server_zone_connections_discarded":  {0},
		"stream_server_zone_connections_processing": {0},
		"stream_server_zone_sessions_2xx":           {0},
		"stream_server_zone_sessions_4xx":           {0},
		"stream_server_zone_sessions_5xx":           {0},
		"stream_upstream_peers":                     {2},
		"stream_upstream_server_active":             {0, 0},
		"stream_upstream_server_bytes_received":     {0, 0},
		"stream_upstream_server_bytes_sent":         {0, 0},
		"stream_upstream_server_connections":        {0, 0},
		"stream_upstream_server_downtime":           {0, 0},
		"stream_upstream_server_state_checking":     {0, 0},
		"stream_upstream_server_state_down":         {0, 0},
		"stream_upstream_server_state_unavail":      {0, 0},
		"stream_upstream_server_state_unhealthy":    {0, 0},
		"stream_upstream_server_state_up":           {1, 1},
		"stream_upstream_zombies":                   {0},
	}, samples(c))
}

func TestCollector_Fields(t *testing.T) {
	const zoneFields = `"requests":1,"discarded":2,"received":3,"sent":4,
		"responses":{"1xx":11,"2xx":12,"3xx":13,"4xx":14,"5xx":15}`
	const peerFields = `"server":"192.0.2.1:80","name":"app.example.com:80","state":"up",
		"active":1,"sent":2,"received":3,"downtime":4999`

	for name, tc := range map[string]struct {
		path, body string
		prefix     string
		want       map[string]float64
	}{
		"connections": {
			path:   "/api/8/connections",
			body:   `{"accepted":1,"dropped":2,"active":3,"idle":4}`,
			prefix: "connections_",
			want:   map[string]float64{"accepted": 1, "dropped": 2, "active": 3, "idle": 4},
		},
		"SSL": {
			path: "/api/8/ssl",
			body: `{"handshakes":1,"handshakes_failed":2,"session_reuses":3,"no_common_protocol":4,"no_common_cipher":5,
				"handshake_timeout":6,"peer_rejected_cert":7,"verify_failures":{"no_cert":8,"expired_cert":9,
				"revoked_cert":10,"hostname_mismatch":11,"other":12}}`,
			prefix: "ssl_",
			want: map[string]float64{
				"handshakes": 1, "handshakes_failed": 2, "session_reuses": 3, "no_common_protocol": 4,
				"no_common_cipher": 5, "handshake_timeout": 6, "peer_rejected_cert": 7,
				"verify_failures_no_cert": 8, "verify_failures_expired_cert": 9, "verify_failures_revoked_cert": 10,
				"verify_failures_hostname_mismatch": 11, "verify_failures_other": 12,
			},
		},
		"HTTP server zone": {
			path:   "/api/8/http/server_zones",
			body:   `{"zone":{"processing":5,` + zoneFields + `}}`,
			prefix: "http_server_zone_",
			want: map[string]float64{
				"requests": 1, "requests_discarded": 2, "requests_processing": 5, "bytes_received": 3, "bytes_sent": 4,
				"responses_1xx": 11, "responses_2xx": 12, "responses_3xx": 13, "responses_4xx": 14, "responses_5xx": 15,
			},
		},
		"HTTP location zone": {
			path:   "/api/8/http/location_zones",
			body:   `{"zone":{` + zoneFields + `}}`,
			prefix: "http_location_zone_",
			want: map[string]float64{
				"requests": 1, "requests_discarded": 2, "bytes_received": 3, "bytes_sent": 4,
				"responses_1xx": 11, "responses_2xx": 12, "responses_3xx": 13, "responses_4xx": 14, "responses_5xx": 15,
			},
		},
		"HTTP upstream": {
			path:   "/api/8/http/upstreams",
			body:   `{"app":{"zone":"shared","keepalive":3,"zombies":4,"peers":[{"id":0},{"id":1,"server":"192.0.2.1:80"}]}}`,
			prefix: "http_upstream_",
			want:   map[string]float64{"peers": 2, "keepalive": 3, "zombies": 4},
		},
		"HTTP upstream server": {
			path: "/api/8/http/upstreams",
			body: `{"app":{"zone":"shared","peers":[{` + peerFields + `,"requests":5,"header_time":6,"response_time":7,
				"responses":{"1xx":11,"2xx":12,"3xx":13,"4xx":14,"5xx":15}}]}}`,
			prefix: "http_upstream_server_",
			want: map[string]float64{
				"active": 1, "bytes_sent": 2, "bytes_received": 3, "downtime": 4, "requests": 5, "header_time": 6,
				"response_time": 7, "responses_1xx": 11, "responses_2xx": 12, "responses_3xx": 13, "responses_4xx": 14,
				"responses_5xx": 15, "state_up": 1, "state_down": 0, "state_draining": 0, "state_unavail": 0,
				"state_checking": 0, "state_unhealthy": 0,
			},
		},
		"HTTP cache": {
			path: "/api/8/http/caches",
			body: `{"cache":{"cold":true,"size":20,
				"hit":{"responses":1,"bytes":10},"stale":{"responses":2,"bytes":20},
				"updating":{"responses":3,"bytes":30},"revalidated":{"responses":4,"bytes":40},
				"miss":{"responses":5,"bytes":50,"responses_written":1,"bytes_written":10},
				"expired":{"responses":6,"bytes":60,"responses_written":2,"bytes_written":20},
				"bypass":{"responses":7,"bytes":70,"responses_written":3,"bytes_written":30}}}`,
			prefix: "http_cache_",
			want: map[string]float64{
				"state_cold": 1, "state_warm": 0, "size": 20,
				"served_responses": 10, "written_responses": 6, "bypassed_responses": 18,
				"served_bytes": 100, "written_bytes": 60, "bypassed_bytes": 180,
			},
		},
		"stream server zone": {
			path: "/api/8/stream/server_zones",
			body: `{"zone":{"processing":1,"connections":2,"discarded":3,"received":4,"sent":5,
				"sessions":{"2xx":12,"4xx":14,"5xx":15}}}`,
			prefix: "stream_server_zone_",
			want: map[string]float64{
				"connections_processing": 1, "connections": 2, "connections_discarded": 3, "bytes_received": 4,
				"bytes_sent": 5, "sessions_2xx": 12, "sessions_4xx": 14, "sessions_5xx": 15,
			},
		},
		"stream upstream": {
			path:   "/api/8/stream/upstreams",
			body:   `{"app":{"zone":"shared","zombies":4,"peers":[{"id":0},{"id":1,"server":"192.0.2.1:80"}]}}`,
			prefix: "stream_upstream_",
			want:   map[string]float64{"peers": 2, "zombies": 4},
		},
		"stream upstream server": {
			path:   "/api/8/stream/upstreams",
			body:   `{"app":{"zone":"shared","peers":[{` + peerFields + `,"connections":5}]}}`,
			prefix: "stream_upstream_server_",
			want: map[string]float64{
				"active": 1, "bytes_sent": 2, "bytes_received": 3, "downtime": 4, "connections": 5, "state_up": 1,
				"state_down": 0, "state_unavail": 0, "state_checking": 0, "state_unhealthy": 0,
			},
		},
		"resolver zone": {
			path: "/api/8/resolvers",
			body: `{"zone":{"requests":{"name":1,"srv":2,"addr":3},"responses":{"noerror":4,"formerr":5,"servfail":6,
				"nxdomain":7,"notimp":8,"refused":9,"timedout":10,"unknown":11}}}`,
			prefix: "resolver_zone_",
			want: map[string]float64{
				"requests_name": 1, "requests_srv": 2, "requests_addr": 3, "responses_noerror": 4,
				"responses_formerr": 5, "responses_servfail": 6, "responses_nxdomain": 7, "responses_notimp": 8,
				"responses_refused": 9, "responses_timedout": 10, "responses_unknown": 11,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, api := newTestCollector(t)
			api.set(tc.path, tc.body)

			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

			got := make(map[string]float64)
			for metric, values := range samples(c) {
				field, ok := strings.CutPrefix(metric, tc.prefix)
				if ok && !strings.HasPrefix(field, "server_") { // an upstream has metrics for itself and for its servers
					require.Len(t, values, 1, metric)
					got[field] = values[0]
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCollector_UpstreamServerStates(t *testing.T) {
	for state, want := range map[string]struct{ http, stream []string }{
		"up":        {http: []string{"up"}, stream: []string{"up"}},
		"down":      {http: []string{"down"}, stream: []string{"down"}},
		"draining":  {http: []string{"draining"}}, // stream servers have no such state
		"unavail":   {http: []string{"unavail"}, stream: []string{"unavail"}},
		"checking":  {http: []string{"checking"}, stream: []string{"checking"}},
		"unhealthy": {http: []string{"unhealthy"}, stream: []string{"unhealthy"}},
		"new state": {},
	} {
		t.Run(state, func(t *testing.T) {
			c, api := newTestCollector(t)
			body := fmt.Sprintf(`{"app":{"zone":"shared","peers":[{"server":"192.0.2.1:80","state":%q}]}}`, state)
			api.set("/api/8/http/upstreams", body)
			api.set("/api/8/stream/upstreams", body)

			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

			got := samples(c)
			assert.Equal(t, want.http, activeStates(got, "http_upstream_server_state_"))
			assert.Equal(t, want.stream, activeStates(got, "stream_upstream_server_state_"))
		})
	}
}

func activeStates(samples map[string][]float64, prefix string) []string {
	var active []string
	for metric, values := range samples {
		if state, ok := strings.CutPrefix(metric, prefix); ok && slices.Contains(values, 1) {
			active = append(active, state)
		}
	}
	return active
}

func TestCollector_PartialResponses(t *testing.T) {
	gap := math.NaN()

	for name, tc := range map[string]struct {
		responses map[string]string
		want      map[string][]float64
	}{
		"only nginx and resolvers available": {
			responses: map[string]string{"/api/8": `["nginx","resolvers"]`},
			want: map[string][]float64{
				"nginx_uptime":               {18},
				"resolver_zone_requests_srv": {0, 2939408},
				"connections_active":         {gap},
				"http_server_zone_requests":  nil,
			},
		},
		"no stream endpoints": {
			responses: map[string]string{"/api/8/stream/server_zones": "", "/api/8/stream/upstreams": ""},
			want: map[string][]float64{
				"http_requests_total":            {8363},
				"http_upstream_peers":            {2},
				"stream_server_zone_connections": nil,
				"stream_upstream_peers":          nil,
			},
		},
		"malformed entry after a valid one": {
			responses: map[string]string{"/api/8/http/caches": `{"first":{"size":9},"second":{"size":"9"}}`},
			want: map[string][]float64{
				"connections_idle": {8},
				"http_cache_size":  nil,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, api := newTestCollector(t)
			for path, body := range tc.responses {
				api.set(path, body)
			}
			require.NoError(t, c.Check(t.Context()))

			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

			got := samples(c)
			for metric, want := range tc.want {
				assert.True(t, slices.EqualFunc(want, got[metric], func(a, b float64) bool {
					return a == b || math.IsNaN(a) && math.IsNaN(b)
				}), "%s: want %v, got %v", metric, want, got[metric])
			}
		})
	}
}

func TestCollector_EndpointDiscovery(t *testing.T) {
	const path = "/api/8/stream/upstreams"
	c, api := newTestCollector(t)
	upstreams := string(readFile(t, "testdata/api-8/stream_upstreams.json"))
	poll := func() {
		collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	}

	api.set(path, "")
	poll()
	api.set(path, upstreams)
	poll()
	assert.Equal(t, 1, api.calls(path), "an endpoint that is gone waits for the next discovery")
	assert.Empty(t, samples(c)["stream_upstream_peers"])

	c.discoveredAt = time.Now().Add(-2 * discoveryInterval)
	poll()
	poll()
	assert.Equal(t, []float64{2}, samples(c)["stream_upstream_peers"])
	assert.Equal(t, 3, api.calls(path))
	assert.Equal(t, 2, api.calls("/api/8"))
	assert.Equal(t, 1, api.calls("/api/"))
}

func TestCollector_DiscoveryFailure(t *testing.T) {
	c, api := newTestCollector(t)
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)

	c.discoveredAt = time.Now().Add(-2 * discoveryInterval)
	api.set("/api/8", "")
	require.ErrorContains(t, failedCycle(t.Context(), t, c), "/api/8' returned HTTP status code: 404")

	collecttest.CollectPlan(t, c, engine)
	assert.NotEmpty(t, samples(c)["http_requests_total"], "the known endpoints are still in use")
	assert.Equal(t, 2, api.calls("/api/8"), "the next attempt waits for the next discovery")
}

func TestCollector_ReusesConnections(t *testing.T) {
	c, api := newTestCollector(t)
	require.NoError(t, c.Check(t.Context()))

	// The server answers only when all requests of a poll have arrived, so each of them needs its own connection.
	for range 3 {
		api.arrived.Add(maxIdleConns)
		api.wait.Store(true)
		collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	}

	assert.LessOrEqual(t, api.connections.Load(), int64(maxIdleConns))
}

func TestCollector_UpstreamServerLifecycle(t *testing.T) {
	const path = "/api/8/http/upstreams"
	c, api := newTestCollector(t)
	api.set("/api/8", `["connections","http"]`)
	api.set("/api/8/http", `["upstreams"]`)
	upstreams := string(readFile(t, "testdata/api-8/http_upstreams.json"))
	engine := collecttest.NewChartEngine(t, c)
	poll := func() serverCharts { return newServerCharts(collecttest.CollectPlan(t, c, engine)) }

	require.NoError(t, c.Check(t.Context()))
	api.set(path, "{}")
	first := poll()
	require.NotEmpty(t, first.created)
	all := first.created
	assert.Equal(t, serverCharts{created: all, gaps: all}, first, "gone after the detection")

	api.set(path, upstreams)
	assert.Equal(t, serverCharts{values: all}, poll())

	renamed := strings.ReplaceAll(upstreams, `"name": "`, `"name": "renamed-`)
	require.NotEqual(t, upstreams, renamed)
	api.set(path, renamed)
	assert.Equal(t, serverCharts{values: all}, poll(), "the name is only a label")

	api.set(path, "{}")
	assert.Equal(t, serverCharts{gaps: all}, poll(), "first miss")
	api.set("/api/8/connections", "invalid")
	require.Error(t, failedCycle(t.Context(), t, c), "a failed poll is not a miss")
	api.set("/api/8/connections", `{"accepted":20}`)
	assert.Equal(t, serverCharts{gaps: all}, poll(), "second miss")
	assert.Equal(t, serverCharts{removed: all}, poll(), "third miss")

	assert.Equal(t, serverCharts{}, poll())
	api.set(path, upstreams)
	assert.Equal(t, serverCharts{created: all, values: all}, poll())
}

// serverCharts lists the charts of upstream servers in a plan by what happens to them.
type serverCharts struct {
	created, removed, values, gaps []string
}

func newServerCharts(plan chartengine.Plan) serverCharts {
	var charts serverCharts
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			if strings.Contains(a.ChartID, "http_upstream_server_") {
				charts.created = append(charts.created, a.ChartID)
			}
		case chartengine.RemoveChartAction:
			if strings.Contains(a.ChartID, "http_upstream_server_") {
				charts.removed = append(charts.removed, a.ChartID)
			}
		case chartengine.UpdateChartAction:
			if !strings.Contains(a.ChartID, "http_upstream_server_") {
				continue
			}
			isGap := func(v chartengine.UpdateDimensionValue) bool { return v.IsEmpty }
			if slices.ContainsFunc(a.Values, isGap) {
				charts.gaps = append(charts.gaps, a.ChartID)
			} else {
				charts.values = append(charts.values, a.ChartID)
			}
		}
	}
	for _, ids := range [][]string{charts.created, charts.removed, charts.values, charts.gaps} {
		slices.Sort(ids)
	}
	return charts
}

func TestCollector_AbortAndRecover(t *testing.T) {
	c, api := newTestCollector(t)
	api.set("/api/8", `["connections"]`)
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)

	api.set("/api/8/connections", "invalid")
	require.ErrorContains(t, failedCycle(t.Context(), t, c), "no metrics collected")
	assert.Empty(t, samples(c))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, failedCycle(ctx, t, c), context.Canceled)

	api.set("/api/8/connections", `{"accepted":6080}`)
	collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, []float64{6080}, samples(c)["connections_accepted"])
}

func failedCycle(ctx context.Context, t *testing.T, c *Collector) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	return c.Collect(ctx)
}

// samples returns the sorted values of every metric in the last successful cycle.
func samples(c *Collector) map[string][]float64 {
	out := make(map[string][]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, v float64) {
		out[name] = append(out[name], v)
	})
	for _, values := range out {
		slices.Sort(values)
	}
	return out
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, b)
	return b
}

// testAPI is an NGINX Plus API with version 8 as the latest one.
type testAPI struct {
	mu        sync.Mutex
	responses map[string]string // an empty response is a 404
	notFound  []byte
	requests  map[string]int

	connections atomic.Int64
	wait        atomic.Bool // hold every request until arrived reaches zero
	arrived     sync.WaitGroup
}

func newTestCollector(t *testing.T) (*Collector, *testAPI) {
	t.Helper()

	api := &testAPI{
		responses: map[string]string{
			"/api/":         string(readFile(t, "testdata/api-8/api_versions.json")),
			"/api/8":        string(readFile(t, "testdata/api-8/endpoints_root.json")),
			"/api/8/http":   string(readFile(t, "testdata/api-8/endpoints_http.json")),
			"/api/8/stream": string(readFile(t, "testdata/api-8/endpoints_stream.json")),
		},
		notFound: readFile(t, "testdata/404.json"),
		requests: make(map[string]int),
	}
	for _, endpoint := range []string{
		endpointNginx, endpointConnections, endpointSSL, endpointResolvers, endpointHTTPRequests,
		endpointHTTPServerZones, endpointHTTPLocationZones, endpointHTTPUpstreams, endpointHTTPCaches,
		endpointStreamServerZones, endpointStreamUpstreams,
	} {
		file := strings.ReplaceAll(endpoint, "/", "_") + ".json"
		api.responses["/api/8/"+endpoint] = string(readFile(t, "testdata/api-8/"+file))
	}

	srv := httptest.NewUnstartedServer(api)
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			api.connections.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, api
}

func (a *testAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if a.wait.Load() {
		a.arrived.Done()
		a.arrived.Wait()
	}

	a.mu.Lock()
	a.requests[r.URL.Path]++
	body := a.responses[r.URL.Path]
	a.mu.Unlock()

	if body == "" {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write(a.notFound)
		return
	}
	_, _ = io.WriteString(w, body)
}

func (a *testAPI) set(path, body string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.responses[path] = body
}

func (a *testAPI) calls(path string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests[path]
}
