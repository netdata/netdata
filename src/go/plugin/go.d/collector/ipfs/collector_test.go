// SPDX-License-Identifier: GPL-3.0-or-later

package ipfs

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := readFile(t, "testdata/config.json")
	configYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		config  Config
		wantErr string
	}{
		"default": {
			config: New().Config,
		},
		"empty URL": {
			wantErr: "config validation: 'url' not set",
		},
		"invalid URL": {
			config:  configWithURL("127.0.0.1:5001"),
			wantErr: "config validation: the URL cannot be parsed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = test.config
			err := c.Init(t.Context())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func configWithURL(url string) Config {
	cfg := New().Config
	cfg.URL = url
	return cfg
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		repo      bool
		pins      bool
		responses rpcResponses
		want      map[string]float64
	}{
		"default": {},
		"repo only": {
			repo: true,
			want: map[string]float64{
				"datastore_used_percent": 0,
				"repo_size":              25495,
				"repo_objects":           1,
			},
		},
		"pins only": {
			pins: true,
			want: map[string]float64{
				"pinned_objects": 1,
				"recursive_pins": 1,
			},
		},
		"whole percent and mixed pin types": {
			repo: true,
			pins: true,
			responses: rpcResponses{
				"/api/v0/stats/repo": `{"RepoSize":919,"StorageMax":1000,"NumObjects":321}`,
				"/api/v0/pin/ls":     `{"Keys":{"a":{"Type":"direct"},"b":{"Type":"recursive"},"c":{"Type":"indirect"}}}`,
			},
			want: map[string]float64{
				"datastore_used_percent": 91,
				"repo_size":              919,
				"repo_objects":           321,
				"pinned_objects":         3,
				"recursive_pins":         1,
			},
		},
		// Kubo reports the largest uint64 when Datastore.StorageMax is empty.
		"unlimited repository": {
			repo: true,
			responses: rpcResponses{
				"/api/v0/stats/repo": `{"RepoSize":32342,"StorageMax":18446744073709551615,"NumObjects":1}`,
			},
			want: map[string]float64{
				"datastore_used_percent": 0,
				"repo_size":              32342,
				"repo_objects":           1,
			},
		},
		"zero storage limit and no pins": {
			repo: true,
			pins: true,
			responses: rpcResponses{
				"/api/v0/stats/repo": `{"RepoSize":42,"StorageMax":0,"NumObjects":2}`,
				"/api/v0/pin/ls":     `{"Keys":{}}`,
			},
			want: map[string]float64{
				"datastore_used_percent": 0,
				"repo_size":              42,
				"repo_objects":           2,
				"pinned_objects":         0,
				"recursive_pins":         0,
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			api := fixtureAPI(t)
			maps.Copy(api, test.responses)
			c := New()
			if test.repo {
				c.QueryRepoAPI = true
			} else {
				delete(api, "/api/v0/stats/repo")
			}
			if test.pins {
				c.QueryPinAPI = true
			} else {
				delete(api, "/api/v0/pin/ls")
			}
			startCollector(t, c, api)
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			want := map[string]float64{
				"bandwidth_in":  20113594,
				"bandwidth_out": 3113852,
				"peers":         6,
			}
			maps.Copy(want, test.want)
			assert.Equal(t, want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_FailedQuery(t *testing.T) {
	for name, test := range map[string]struct {
		path    string
		body    string
		wantErr string
	}{
		"not IPFS": {
			path:    "/api/v0/stats/bw",
			body:    `{"other":1}`,
			wantErr: "no RateIn or RateOut",
		},
		"missing inbound rate": {
			path:    "/api/v0/stats/bw",
			body:    `{"TotalIn":1,"TotalOut":2,"RateOut":0}`,
			wantErr: "no RateIn or RateOut",
		},
		"missing outbound rate": {
			path:    "/api/v0/stats/bw",
			body:    `{"TotalIn":1,"TotalOut":2,"RateIn":0}`,
			wantErr: "no RateIn or RateOut",
		},
		"malformed bandwidth": {
			path:    "/api/v0/stats/bw",
			body:    "invalid",
			wantErr: "error on parsing response",
		},
		"peers unavailable": {
			path:    "/api/v0/swarm/peers",
			wantErr: "/api/v0/swarm/peers' returned HTTP status code: 404",
		},
		"repo unavailable": {
			path:    "/api/v0/stats/repo",
			wantErr: "/api/v0/stats/repo' returned HTTP status code: 404",
		},
		"malformed pins": {
			path:    "/api/v0/pin/ls",
			body:    "invalid",
			wantErr: "error on parsing response",
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := fixtureAPI(t)
			api[test.path] = test.body
			c := New()
			c.QueryRepoAPI, c.QueryPinAPI = true, true
			startCollector(t, c, api)

			require.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantErr)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_UnreachableEndpoint(t *testing.T) {
	srv := httptest.NewServer(fixtureAPI(t))
	srv.Close()
	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	require.Error(t, c.Check(t.Context()))
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
}

func TestCollector_CanceledRequest(t *testing.T) {
	c := New()
	startCollector(t, c, fixtureAPI(t))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

// rpcResponses serves response bodies by path. Like Kubo, it accepts only POST; an empty body stands for a missing endpoint.
type rpcResponses map[string]string

func fixtureAPI(t *testing.T) rpcResponses {
	t.Helper()
	return rpcResponses{
		"/api/v0/stats/bw":    string(readFile(t, "testdata/api_v0_stats_bw.json")),
		"/api/v0/swarm/peers": string(readFile(t, "testdata/api_v0_swarm_peers.json")),
		"/api/v0/stats/repo":  string(readFile(t, "testdata/api_v0_stats_repo.json")),
		"/api/v0/pin/ls":      string(readFile(t, "testdata/api_v0_pin_ls.json")),
	}
}

func (api rpcResponses) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "405 - Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	body := api[r.URL.Path]
	if body == "" {
		http.NotFound(w, r)
		return
	}
	_, _ = io.WriteString(w, body)
}

func startCollector(t *testing.T, c *Collector, handler http.Handler) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}
