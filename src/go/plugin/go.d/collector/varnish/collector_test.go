// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataVarnish71, _ = os.ReadFile("testdata/v7.1/varnishstat.txt")
	// Varnish 7.6 after `varnishadm stop`: varnishstat prints only the MGT counters.
	dataVarnish76ChildStopped, _ = os.ReadFile("testdata/v7.6/varnishstat-child-stopped.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":            dataConfigJSON,
		"dataConfigYAML":            dataConfigYAML,
		"dataVarnish71":             dataVarnish71,
		"dataVarnish76ChildStopped": dataVarnish76ChildStopped,
	} {
		require.NotEmpty(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		dockerContainer string
		want            func(c *Collector) varnishstatRunner
	}{
		"host": {
			want: func(c *Collector) varnishstatRunner {
				return &ndsudoVarnishstat{
					Logger:       c.Logger,
					timeout:      2 * time.Second,
					instanceName: "cache",
				}
			},
		},
		"docker container": {
			dockerContainer: "varnish",
			want: func(*Collector) varnishstatRunner {
				return &dockerVarnishstat{
					timeout:      2 * time.Second,
					instanceName: "cache",
					container:    "varnish",
				}
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.InstanceName = "cache"
			c.DockerContainer = test.dockerContainer

			require.NoError(t, c.Init(t.Context()))

			assert.Equal(t, test.want(c), c.varnishstat)
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })

	require.NoError(t, c.Init(t.Context()))
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		varnishstat mockVarnishstat
		wantErr     error
	}{
		"Varnish 7.1": {
			varnishstat: mockVarnishstat{
				output: dataVarnish71,
			},
		},
		"varnishstat fails": {
			varnishstat: mockVarnishstat{
				err: errVarnishstat,
			},
			wantErr: errVarnishstat,
		},
		"no known statistics": {
			varnishstat: mockVarnishstat{
				output: []byte("MAIN.sess_fail 22 0.00 Session accept failures\n"),
			},
			wantErr: errNoStats,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.varnishstat = &test.varnishstat

			err := c.Check(t.Context())

			if test.wantErr != nil {
				assert.ErrorIs(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq, "Check must not write metrics")
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		output []byte
		want   map[string]float64
		// The report has every charted field, so every chart and dimension materializes.
		complete bool
	}{
		"Varnish 7.1": {
			output:   dataVarnish71,
			complete: true,
			want: map[string]float64{
				"main_backend_busy":      0,
				"main_backend_conn":      2,
				"main_backend_fail":      0,
				"main_backend_recycle":   4,
				"main_backend_req":       4,
				"main_backend_retry":     0,
				"main_backend_reuse":     2,
				"main_backend_unhealthy": 0,
				"main_cache_hit":         0,
				"main_cache_hitmiss":     0,
				"main_cache_hitpass":     0,
				"main_cache_miss":        0,
				"main_client_req":        4,
				"main_esi_errors":        0,
				"main_esi_warnings":      0,
				"main_n_expired":         0,
				"main_n_lru_moved":       0,
				"main_n_lru_nuked":       0,
				"main_sess_conn":         4,
				"main_sess_dropped":      0,
				"main_thread_queue_len":  0,
				"main_threads":           200,
				"main_threads_created":   200,
				"main_threads_destroyed": 0,
				"main_threads_failed":    0,
				"main_threads_limited":   0,
				"main_uptime":            33834,
				"mgt_uptime":             33833,
				"mgt_child_start":        1,
				"mgt_child_exit":         0,
				"mgt_child_stop":         0,
				"mgt_child_died":         0,
				"mgt_child_dump":         0,
				"mgt_child_panic":        0,
				`backend_bereq_bodybytes{backend="boot.default"}`:  0,
				`backend_bereq_hdrbytes{backend="boot.default"}`:   5214,
				`backend_beresp_bodybytes{backend="boot.default"}`: 1170,
				`backend_beresp_hdrbytes{backend="boot.default"}`:  753,
				`backend_bereq_bodybytes{backend="boot.nginx2"}`:   0,
				`backend_bereq_hdrbytes{backend="boot.nginx2"}`:    0,
				`backend_beresp_bodybytes{backend="boot.nginx2"}`:  0,
				`backend_beresp_hdrbytes{backend="boot.nginx2"}`:   0,
				`storage_g_alloc{storage="SMA.Transient"}`:         0,
				`storage_g_bytes{storage="SMA.Transient"}`:         0,
				`storage_g_space{storage="SMA.Transient"}`:         0,
				`storage_g_alloc{storage="SMA.s0"}`:                0,
				`storage_g_bytes{storage="SMA.s0"}`:                0,
				`storage_g_space{storage="SMA.s0"}`:                268435456,
			},
		},
		// The child counters keep coming while the child is stopped; the MAIN fields are gaps, not zeros.
		"Varnish 7.6 with the child stopped": {
			output: dataVarnish76ChildStopped,
			want: map[string]float64{
				"mgt_uptime":      241,
				"mgt_child_start": 6,
				"mgt_child_exit":  0,
				"mgt_child_stop":  0,
				"mgt_child_died":  4,
				"mgt_child_dump":  2,
				"mgt_child_panic": 1,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.varnishstat = &mockVarnishstat{
				output: test.output,
			}

			got, err := collectValues(c)
			require.NoError(t, err)

			assert.Equal(t, test.want, got)
			if test.complete {
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			}
		})
	}
}

func TestCollector_CollectFailure(t *testing.T) {
	tests := map[string]struct {
		varnishstat mockVarnishstat
		wantErr     error
	}{
		"varnishstat fails": {
			varnishstat: mockVarnishstat{
				err: errVarnishstat,
			},
			wantErr: errVarnishstat,
		},
		"no known statistics": {
			varnishstat: mockVarnishstat{
				output: []byte("MAIN.cache_hit invalid . Cache hits\n"),
			},
			wantErr: errNoStats,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.varnishstat = &mockVarnishstat{
				output: dataVarnish71,
			}
			_, err := collectValues(c)
			require.NoError(t, err)

			c.varnishstat = &test.varnishstat
			_, err = collectValues(c)

			assert.ErrorIs(t, err, test.wantErr)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.EqualValues(t, 1, meta.LastSuccessSeq)

			c.varnishstat = &mockVarnishstat{
				output: []byte("MAIN.cache_hit 67 . Cache hits\n"),
			}
			got, err := collectValues(c)
			require.NoError(t, err)
			assert.Equal(t, 67.0, got["main_cache_hit"])
		})
	}
}

func TestCollector_ContextCanceledDuringVarnishstat(t *testing.T) {
	tests := map[string]func(*Collector, context.Context) error{
		"check":   (*Collector).Check,
		"collect": (*Collector).Collect,
	}

	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := New()
			// The host command ignores the context, so the collector checks it after the command.
			c.varnishstat = &mockVarnishstat{
				output: dataVarnish71,
				onRun:  cancel,
			}

			assert.ErrorIs(t, run(c, ctx), context.Canceled)
		})
	}
}

// collectValues runs one collection and returns the stored values by metric name and backend or storage label.
// Gaps (fields the report does not have) are left out.
func collectValues(c *Collector) (map[string]float64, error) {
	if _, err := collecttest.CollectScalarSeries(c); err != nil {
		return nil, err
	}
	values := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		if math.IsNaN(value) {
			return
		}
		for _, key := range []string{"backend", "storage"} {
			if instance, ok := labels.Get(key); ok {
				name += fmt.Sprintf("{%s=%q}", key, instance)
			}
		}
		values[name] = value
	})
	return values, nil
}

var errVarnishstat = errors.New("varnishstat failed")

type mockVarnishstat struct {
	output []byte
	err    error
	onRun  func()
}

func (m *mockVarnishstat) run(context.Context) ([]byte, error) {
	if m.onRun != nil {
		m.onRun()
	}
	return m.output, m.err
}
