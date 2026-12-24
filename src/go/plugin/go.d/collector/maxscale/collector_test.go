// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import (
	"context"
	_ "embed"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	//go:embed testdata/config.json
	dataConfigJSON []byte
	//go:embed testdata/config.yaml
	dataConfigYAML []byte

	//go:embed testdata/v24.02.3/maxscale.json
	dataMaxScale string
	//go:embed testdata/v24.02.3/maxscale_threads.json
	dataThreads string
	//go:embed testdata/v24.02.3/servers.json
	dataServers string
)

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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8989" },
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
	c, _ := newTestCollector(t)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	const server = `{address="127.0.0.1:3306",server="kek"}`
	want := map[string]float64{
		"uptime":                      61298,
		"threads_reads":               68359,
		"threads_writes":              0,
		"threads_accepts":             0,
		"threads_errors":              0,
		"threads_hangups":             0,
		"threads_sessions":            0,
		"threads_zombies":             0,
		"threads_current_fds":         3,
		"threads_active":              1,
		"threads_draining":            0,
		"threads_dormant":             0,
		"threads_qc_cache_hits":       0,
		"threads_qc_cache_misses":     0,
		"threads_qc_cache_inserts":    0,
		"threads_qc_cache_evictions":  0,
		"server_connections" + server: 0,
	}
	assert.Equal(t, want, got)
	assert.Equal(t, []string{"down"}, serverActiveStates(t, c, "kek", "127.0.0.1:3306"))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_ThreadTotals(t *testing.T) {
	c, srv := newTestCollector(t)
	// Every total is different, so that no two metrics can be mixed up.
	srv.threads = `{"data":[
		{"attributes":{"stats":{"state":"Active","reads":100,"writes":200,"accepts":300,"errors":400,"hangups":500,
			"sessions":600,"zombies":700,"current_descriptors":800,
			"query_classifier_cache":{"hits":900,"misses":1000,"inserts":1100,"evictions":1200}}}},
		{"attributes":{"stats":{"state":"Active","reads":1,"writes":2,"accepts":3,"errors":4,"hangups":5,
			"sessions":6,"zombies":7,"current_descriptors":8,
			"query_classifier_cache":{"hits":9,"misses":10,"inserts":11,"evictions":12}}}},
		{"attributes":{"stats":{"state":"Active"}}},
		{"attributes":{"stats":{"state":"Draining"}}},
		{"attributes":{"stats":{"state":"Draining"}}},
		{"attributes":{"stats":{"state":"Dormant"}}}
	]}`
	srv.servers = `{"data":[]}`

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"uptime":                     61298,
		"threads_reads":              101,
		"threads_writes":             202,
		"threads_accepts":            303,
		"threads_errors":             404,
		"threads_hangups":            505,
		"threads_sessions":           606,
		"threads_zombies":            707,
		"threads_current_fds":        808,
		"threads_active":             3,
		"threads_draining":           2,
		"threads_dormant":            1,
		"threads_qc_cache_hits":      909,
		"threads_qc_cache_misses":    1010,
		"threads_qc_cache_inserts":   1111,
		"threads_qc_cache_evictions": 1212,
	}, got)
}

// Every case has the fields that MaxScale of this version reports.
func TestCollector_ThreadsOfOldVersions(t *testing.T) {
	tests := map[string]struct {
		stats string
		want  map[string]float64
	}{
		"before 22.08": {
			stats: `{"reads":5}`,
			want:  map[string]float64{},
		},
		"22.08": {
			stats: `{"reads":5,"sessions":2,"zombies":0}`,
			want:  map[string]float64{"threads_sessions": 4, "threads_zombies": 0},
		},
		"23.02": {
			stats: `{"reads":5,"sessions":2,"zombies":0,"state":"Active"}`,
			want: map[string]float64{
				"threads_sessions": 4,
				"threads_zombies":  0,
				"threads_active":   2,
				"threads_draining": 0,
				"threads_dormant":  0,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, srv := newTestCollector(t)
			thread := `{"attributes":{"stats":` + test.stats + `}}`
			srv.threads = `{"data":[` + thread + `,` + thread + `]}`

			series, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, 10.0, series["threads_reads"])

			got := make(map[string]float64)
			for _, name := range []string{
				"threads_sessions", "threads_zombies", "threads_active", "threads_draining", "threads_dormant",
			} {
				if value, ok := series[name]; ok {
					got[name] = value
				}
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	const (
		denied   = "MaxScale denied access; check the username and password, and the addresses that its REST API allows"
		notFound = "MaxScale REST API not found; check that the URL is correct"
		notMaxSc = "the response is not from the MaxScale REST API"
	)

	tests := map[string]struct {
		prepare    func(*testMaxScale)
		wantErr    string
		wantPublic string
	}{
		"access denied": {
			prepare:    func(s *testMaxScale) { s.status = http.StatusUnauthorized },
			wantErr:    denied + ": GET '",
			wantPublic: denied,
		},
		"no REST API": {
			prepare:    func(s *testMaxScale) { s.status = http.StatusNotFound },
			wantErr:    notFound + ": GET '",
			wantPublic: notFound,
		},
		"shutting down": {
			prepare: func(s *testMaxScale) { s.status = http.StatusServiceUnavailable },
			wantErr: "returned HTTP status code: 503",
		},
		"other application": {
			prepare:    func(s *testMaxScale) { s.maxscale = `{"status":"ok"}` },
			wantErr:    notMaxSc,
			wantPublic: notMaxSc,
		},
		"HTML page": {
			prepare: func(s *testMaxScale) { s.maxscale = "<html><body>Welcome</body></html>" },
			wantErr: "error on parsing response",
		},
		"invalid threads": {
			prepare: func(s *testMaxScale) { s.threads = `{"data":false}` },
			wantErr: "error on parsing response",
		},
		"invalid servers": {
			prepare: func(s *testMaxScale) { s.servers = `{"data":false}` },
			wantErr: "error on parsing response",
		},
		"connection refused": {
			prepare: func(s *testMaxScale) { s.Close() },
			wantErr: "error on HTTP request",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, srv := newTestCollector(t)
			test.prepare(srv)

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

func TestCollector_Requests(t *testing.T) {
	const username, password = "netdata", "test-password"

	c, srv := newTestCollector(t)
	srv.username, srv.password = username, password
	assert.Error(t, c.Check(t.Context()))

	c.URL += "/base"
	c.Username, c.Password = username, password
	srv.paths = nil
	require.NoError(t, c.Check(t.Context()))
	assert.Equal(t, []string{"/base/maxscale", "/base/maxscale/threads", "/base/servers"}, srv.paths)
}

func TestCollector_CanceledRequest(t *testing.T) {
	c, srv := newTestCollector(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
	assert.Empty(t, srv.paths)
}

// testMaxScale is a MaxScale REST API. Tests change its fields between collections.
type testMaxScale struct {
	*httptest.Server

	maxscale string
	threads  string
	servers  string
	status   int // of every response, if set

	username string
	password string

	paths []string // of the requests so far
}

func (s *testMaxScale) handler() http.Handler {
	serve := func(body *string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s.paths = append(s.paths, r.URL.Path)
			if s.username != "" {
				if user, pass, _ := r.BasicAuth(); user != s.username || pass != s.password {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
			}
			if s.status != 0 {
				w.WriteHeader(s.status)
				return
			}
			_, _ = io.WriteString(w, *body)
		}
	}

	mux := http.NewServeMux()
	for _, prefix := range []string{"", "/base"} {
		mux.HandleFunc("GET "+prefix+"/maxscale", serve(&s.maxscale))
		mux.HandleFunc("GET "+prefix+"/maxscale/threads", serve(&s.threads))
		mux.HandleFunc("GET "+prefix+"/servers", serve(&s.servers))
	}
	return mux
}

func newTestCollector(t *testing.T) (*Collector, *testMaxScale) {
	t.Helper()
	srv := &testMaxScale{
		maxscale: dataMaxScale,
		threads:  dataThreads,
		servers:  dataServers,
	}
	srv.Server = httptest.NewServer(srv.handler())
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, srv
}
