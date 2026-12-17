// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import (
	"context"
	"errors"
	"math"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	for name, container := range map[string]string{"host": "", "docker": "cache"} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.InstanceName = "example"
			c.DockerContainer = container
			require.NoError(t, c.Init(t.Context()))
			if container == "" {
				assert.Equal(t, &varnishstatExec{
					Logger:       c.Logger,
					timeout:      c.Timeout.Duration(),
					instanceName: c.InstanceName,
				}, c.exec)
			} else {
				assert.Equal(t, &varnishstatDockerExec{
					Logger:       c.Logger,
					timeout:      c.Timeout.Duration(),
					instanceName: c.InstanceName,
					container:    container,
				}, c.exec)
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.exec = &mockVarnishstat{
		data: readFile(t, "testdata/v7.1/varnishstat.txt"),
	}
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		data    []byte
		err     error
		wantErr bool
	}{
		"varnish 7.1":     {data: readFile(t, "testdata/v7.1/varnishstat.txt")},
		"management only": {data: []byte("MGT.child_start 1 0.00 Child process started")},
		"command failure": {err: errors.New("command failed"), wantErr: true},
		"empty":           {wantErr: true},
		"unrecognized and malformed": {
			data: []byte(`invalid response
MAIN.threads 123
MAIN.sess_fail 22 0.00 Failures
MAIN.cache_hit - . Missing
VBE.boot.x.extra.bereq_bodybytes 10 . Invalid
SMA.s0.c_req 42 . Unknown
`),
			wantErr: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = &mockVarnishstat{
				data: test.data,
				err:  test.err,
			}
			err := c.Check(t.Context())
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c := New()
	c.exec = &mockVarnishstat{
		data: readFile(t, "testdata/v7.1/varnishstat.txt"),
	}
	require.NoError(t, collectCycle(t, c, t.Context()))
	defer c.Cleanup(t.Context())

	want := map[string]map[string]float64{
		"": {
			"main_backend_busy": 0, "main_backend_conn": 2, "main_backend_fail": 0,
			"main_backend_recycle": 4, "main_backend_req": 4, "main_backend_retry": 0,
			"main_backend_reuse": 2, "main_backend_unhealthy": 0,
			"main_cache_hit": 0, "main_cache_hitmiss": 0, "main_cache_hitpass": 0, "main_cache_miss": 0,
			"main_client_req": 4, "main_esi_errors": 0, "main_esi_warnings": 0,
			"main_n_expired": 0, "main_n_lru_limited": 0, "main_n_lru_moved": 0, "main_n_lru_nuked": 0,
			"main_sess_conn": 4, "main_sess_dropped": 0, "main_thread_queue_len": 0,
			"main_threads": 200, "main_threads_created": 200, "main_threads_destroyed": 0,
			"main_threads_failed": 0, "main_threads_limited": 0, "main_uptime": 33834,
			"mgt_child_died": 0, "mgt_child_dump": 0, "mgt_child_exit": 0, "mgt_child_panic": 0,
			"mgt_child_start": 1, "mgt_child_stop": 0, "mgt_uptime": 33833,
		},
		"SMA.Transient": {"storage_g_alloc": 0, "storage_g_bytes": 0, "storage_g_space": 0},
		"SMA.s0":        {"storage_g_alloc": 0, "storage_g_bytes": 0, "storage_g_space": 268435456},
		"boot.default": {
			"backend_bereq_bodybytes": 0, "backend_bereq_hdrbytes": 5214,
			"backend_beresp_bodybytes": 1170, "backend_beresp_hdrbytes": 753,
		},
		"boot.nginx2": {
			"backend_bereq_bodybytes": 0, "backend_bereq_hdrbytes": 0,
			"backend_beresp_bodybytes": 0, "backend_beresp_hdrbytes": 0,
		},
	}
	assert.Equal(t, want, seriesByInstance(c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_PartialStatistics(t *testing.T) {
	c := New()
	c.exec = &mockVarnishstat{
		data: []byte(`
MAIN.cache_hit 17 0.00 Cache hits
MAIN.cache_hit 23 0.00 Cache hits
MAIN.cache_miss invalid 0.00 Cache misses
MAIN.cache_hitpass 0 0.00 Cache hits for pass
VBE.blue.default.bereq_hdrbytes 5 . Request header bytes
VBE.green.default.bereq_hdrbytes 8 . Request header bytes
SMF.s0.g_bytes 10 . Bytes outstanding
MSE.s0.g_alloc 2 . Allocations outstanding
SMA.s0.g_space invalid . Bytes available
SMA.s1.c_req 1 . Allocation requests
VBE.boot.default(127.0.0.1,,81).happy 1 . Health
`),
	}
	require.NoError(t, collectCycle(t, c, t.Context()))
	got := seriesByInstance(c)
	for _, values := range got {
		for name, value := range values {
			if math.IsNaN(value) {
				delete(values, name)
			}
		}
	}
	assert.Equal(t, map[string]map[string]float64{
		"":              {"main_cache_hit": 23, "main_cache_hitpass": 0},
		"blue.default":  {"backend_bereq_hdrbytes": 5},
		"green.default": {"backend_bereq_hdrbytes": 8},
		"SMF.s0":        {"storage_g_bytes": 10},
		"MSE.s0":        {"storage_g_alloc": 2},
	}, got)
}

func TestCollector_FailedCycle(t *testing.T) {
	commandErr := errors.New("command failed")
	canceled, cancel := context.WithCancel(t.Context())
	defer cancel()
	for name, test := range map[string]struct {
		exec    mockVarnishstat
		ctx     context.Context
		wantErr error
	}{
		"command failure": {
			exec:    mockVarnishstat{err: commandErr},
			wantErr: commandErr,
		},
		"no usable metrics": {
			exec: mockVarnishstat{data: []byte("MAIN.cache_hit invalid . Cache hits")},
		},
		"canceled during acquisition": {
			exec: mockVarnishstat{
				data:   []byte("MAIN.cache_hit 55 . Cache hits"),
				onCall: cancel,
			},
			ctx:     canceled,
			wantErr: context.Canceled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = &mockVarnishstat{
				data: readFile(t, "testdata/v7.1/varnishstat.txt"),
			}
			require.NoError(t, collectCycle(t, c, t.Context()))
			ctx := test.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			c.exec = &test.exec
			err := collectCycle(t, c, ctx)
			require.Error(t, err)
			if test.wantErr != nil {
				assert.ErrorIs(t, err, test.wantErr)
			}
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.EqualValues(t, 1, meta.LastSuccessSeq)
			c.exec = &mockVarnishstat{
				data: []byte("MAIN.cache_hit 67 . Cache hits"),
			}
			require.NoError(t, collectCycle(t, c, t.Context()))
			assert.Equal(t, 67.0, seriesByInstance(c)[""]["main_cache_hit"])
		})
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func collectCycle(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func seriesByInstance(c *Collector) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		instance, ok := labels.Get("backend")
		if !ok {
			instance, _ = labels.Get("storage")
		}
		if out[instance] == nil {
			out[instance] = make(map[string]float64)
		}
		out[instance][name] = value
	})
	return out
}

type mockVarnishstat struct {
	data   []byte
	err    error
	onCall func()
}

func (m *mockVarnishstat) statistics(context.Context) ([]byte, error) {
	if m.onCall != nil {
		m.onCall()
	}
	return m.data, m.err
}
