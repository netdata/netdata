// SPDX-License-Identifier: GPL-3.0-or-later

package phpdaemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	cfgJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	cfgYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, &Collector{}, cfgJSON, cfgYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr bool
	}{
		"default config": {prepare: func(*Collector) {}},
		"missing URL": {
			prepare: func(c *Collector) { c.URL = "" },
			wantErr: true,
		},
		"missing CA file": {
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
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	data, err := os.ReadFile("testdata/fullstatus.json")
	require.NoError(t, err)
	c := newTestCollector(t, respond(string(data)))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"workers_alive":       350,
		"workers_shutdown":    500,
		"workers_idle":        50,
		"workers_busy":        200,
		"workers_reloading":   100,
		"workers_preinit":     20,
		"workers_init":        20,
		"workers_initialized": 10,
		`uptime_seconds{measure_field="seconds"}`: 15765,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_UptimeNotDetected(t *testing.T) {
	for name, first := range map[string]string{
		"absent": `{"idle": 1}`,
		"null":   `{"idle": 1, "uptime": null}`,
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, respond(first, `{"idle": 9, "init": 2, "preinit": 1, "initialized": 99, "uptime": 50}`))
			require.NoError(t, c.Check(t.Context()))

			got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			assert.Equal(t, map[string]float64{
				"workers_alive":       0,
				"workers_shutdown":    0,
				"workers_idle":        9,
				"workers_busy":        0,
				"workers_reloading":   0,
				"workers_preinit":     1,
				"workers_init":        2,
				"workers_initialized": 6,
			}, got)
		})
	}
}

func TestCollector_UptimeGapAndRecovery(t *testing.T) {
	// Detect zero as a reading, then omit uptime beyond both chart expiry and store retention.
	const gaps = 12
	pages := []string{`{"idle": 1, "uptime": 0}`}
	for range gaps {
		pages = append(pages, `{"idle": 1}`)
	}
	pages = append(pages, `{"idle": 1, "uptime": 13}`)
	c := newTestCollector(t, respond(pages...))
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// Only uptime is unavailable. Follow that chart through every poll without pinning its ID.
	history := make(map[string][]chartengine.UpdateDimensionValue)
	for i := range gaps + 1 {
		plan := collecttest.CollectPlan(t, c, engine)
		for _, action := range plan.Actions {
			if i > 0 {
				require.Equal(t, chartengine.ActionUpdateChart, action.Kind())
			}
			if update, ok := action.(chartengine.UpdateChartAction); ok {
				history[update.ChartID] = append(history[update.ChartID], update.Values...)
			}
		}
	}

	var uptime []chartengine.UpdateDimensionValue
	for _, values := range history {
		if values[0].IsEmpty {
			require.Nil(t, uptime, "unexpected second chart with a gap")
			uptime = values
		}
	}
	require.Len(t, uptime, gaps+1)
	for _, reading := range uptime[:gaps] {
		assert.True(t, reading.IsEmpty)
	}
	assert.False(t, uptime[gaps].IsEmpty)
	assert.EqualValues(t, 13, uptime[gaps].Int64)
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	tests := map[string]http.HandlerFunc{
		"HTTP error":   http.NotFound,
		"invalid JSON": respond("hello and goodbye"),
		"wrong type":   respond(`{"idle": "busy"}`),
	}
	for name, handler := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, handler)
			assert.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_FailedPollDoesNotDecideUptime(t *testing.T) {
	c := newTestCollector(t, respond("{", `{"uptime": 0}`))
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)

	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	const key = `uptime_seconds{measure_field="seconds"}`
	require.Contains(t, got, key)
	assert.Zero(t, got[key])
}

func TestCollector_UnreachableEndpoint(t *testing.T) {
	ts := httptest.NewServer(http.NotFoundHandler())
	ts.Close()

	c := New()
	c.URL = ts.URL
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	assert.Error(t, c.Check(t.Context()))
	_, err := collecttest.CollectScalarSeries(c)
	assert.Error(t, err)
}

func TestCollector_CanceledRequest(t *testing.T) {
	c := newTestCollector(t, respond(`{"idle": 1}`))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)

	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	c := New()
	c.URL = ts.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func respond(pages ...string) http.HandlerFunc {
	var requests atomic.Int32
	return func(w http.ResponseWriter, _ *http.Request) {
		i := min(int(requests.Add(1))-1, len(pages)-1)
		_, _ = w.Write([]byte(pages[i]))
	}
}
