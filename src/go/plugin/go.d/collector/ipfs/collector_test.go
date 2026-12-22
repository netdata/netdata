// SPDX-License-Identifier: GPL-3.0-or-later

package ipfs

import (
	"context"
	"io"
	"maps"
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
			wantErr: "url not set",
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
		"no storage limit or pins": {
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
				c.QueryRepoApi = true
			} else {
				delete(api, "/api/v0/stats/repo")
			}
			if test.pins {
				c.QueryPinApi = true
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

func TestCollector_AbortAndRecover(t *testing.T) {
	for name, test := range map[string]struct {
		path string
		body string
	}{
		"not IPFS":              {"/api/v0/stats/bw", `{"other":1}`},
		"missing inbound rate":  {"/api/v0/stats/bw", `{"RateOut":0}`},
		"missing outbound rate": {"/api/v0/stats/bw", `{"RateIn":0}`},
		"malformed bandwidth":   {"/api/v0/stats/bw", "invalid"},
		"peers unavailable":     {"/api/v0/swarm/peers", ""},
		"repo unavailable":      {"/api/v0/stats/repo", ""},
		"malformed pins":        {"/api/v0/pin/ls", "invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			healthy := fixtureAPI(t)
			broken := maps.Clone(healthy)
			broken["/api/v0/stats/bw"] = `{"TotalIn":123,"TotalOut":456,"RateIn":0,"RateOut":0}`
			broken[test.path] = test.body
			var fail atomic.Bool
			c := New()
			c.QueryRepoApi, c.QueryPinApi = true, true
			startCollector(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if fail.Load() {
					broken.ServeHTTP(w, r)
					return
				}
				healthy.ServeHTTP(w, r)
			}))

			first, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			seq := c.MetricStore().Read().CollectMeta().LastSuccessSeq
			fail.Store(true)
			require.Error(t, c.Check(t.Context()))
			_, err = collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			reader := c.MetricStore().Read(metrix.ReadRaw())
			assert.Equal(t, metrix.CollectStatusFailed, reader.CollectMeta().LastAttemptStatus)
			assert.Equal(t, seq, reader.CollectMeta().LastSuccessSeq)
			in, found := reader.Value("bandwidth_in", nil)
			require.True(t, found)
			assert.Equal(t, first["bandwidth_in"], in)

			fail.Store(false)
			recovered, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, first, recovered)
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

	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	err := c.Collect(ctx)
	cycle.AbortCycle()
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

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
	body := api[r.URL.Path]
	if r.Method != http.MethodPost || body == "" {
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
