// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
)

func TestCollector_CheckProbesOnlyInfoAll(t *testing.T) {
	mock := newGarnetMock(dataGarnetInfoCommandstats)
	c := newTestCollector(t, mock)
	require.NoError(t, c.Check(t.Context()))
	assert.Equal(t, map[string]int{"all": 1}, mock.infoCalls)
	assert.Zero(t, mock.pingCalls)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
}

func TestCollector_OptionalCapabilities(t *testing.T) {
	const server = "# Server\nredis_version:7.4.0\n"
	const capabilities = "aof_enabled:1\nmaster_last_io_seconds_ago:20\n"
	const readings = "aof_current_size:120\naof_base_size:60\nmaster_link_status:down\n"
	info := map[string][]byte{"all": []byte(server + readings)}
	c := newInfoOnlyCollector(t, info)
	assert.Empty(t, collectMetrics(t, c))

	// The capability indicators can follow their readings.
	info["all"] = []byte(server + readings + capabilities)
	want := map[string]float64{
		"aof_current_size":                              120,
		"aof_base_size":                                 60,
		"master_last_io_seconds_ago":                    20,
		`master_link_status{master_link_status="up"}`:   0,
		`master_link_status{master_link_status="down"}`: 1,
	}
	assert.Equal(t, want, collectMetrics(t, c))

	// Capabilities discovered during Check survive a first poll missing the indicators.
	c = newInfoOnlyCollector(t, info)
	require.NoError(t, c.Check(t.Context()))
	info["all"] = []byte(server + readings)
	delete(want, "master_last_io_seconds_ago")
	assert.Equal(t, want, collectMetrics(t, c))
}

func TestCollector_AbortAndRecover(t *testing.T) {
	const server = "# Server\nredis_version:7.4.0\nuptime_in_seconds:"
	mock := &mockRedisClient{info: map[string][]byte{"all": []byte(server + "10\n")}}
	c := newTestCollector(t, mock)
	collectMetrics(t, c)

	// Cancellation during PING must discard the already staged INFO readings.
	mock.info["all"] = []byte(server + "20\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	mock.ping = func() error {
		cancel()
		return ctx.Err()
	}
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cc := store.CycleController()
	cc.BeginCycle()
	err := c.Collect(ctx)
	cc.AbortCycle()
	require.ErrorIs(t, err, context.Canceled)
	reader := store.Read(metrix.ReadRaw())
	assert.Equal(t, metrix.CollectStatusFailed, reader.CollectMeta().LastAttemptStatus)
	v, ok := reader.Value("uptime_in_seconds", nil)
	require.True(t, ok)
	assert.Equal(t, float64(10), v)

	mock.ping = nil
	cc.BeginCycle()
	require.NoError(t, c.Collect(t.Context()))
	require.NoError(t, cc.CommitCycleSuccess())
	v, ok = store.Read().Value("uptime_in_seconds", nil)
	require.True(t, ok)
	assert.Equal(t, float64(20), v)
}

func TestCollector_PingFailures(t *testing.T) {
	mock := &mockRedisClient{info: map[string][]byte{"all": []byte("redis_version:7.4.0\nuptime_in_seconds:10\n")}}
	c := newTestCollector(t, mock)
	mock.ping = func() error {
		if mock.pingCalls == 2 {
			return nil
		}
		return errors.New("ping failed")
	}
	mx := collectMetrics(t, c)
	assert.Equal(t, c.PingSamples, mock.pingCalls)
	// Only one PING succeeded.
	require.Contains(t, mx, "ping_latency_min")
	assert.Equal(t, mx["ping_latency_min"], mx["ping_latency_max"])
	assert.Equal(t, mx["ping_latency_min"], mx["ping_latency_avg"])
	// The next window has no successes. No latency carries over.
	assert.Equal(t, map[string]float64{"uptime_in_seconds": 10}, collectMetrics(t, c))
}

// Empty DBs and idle commands can disappear from INFO for many polls.
func TestCollector_DynamicDimensionGaps(t *testing.T) {
	const server = "redis_version:7.4.0\n"
	const stats = "# Commandstats\ncmdstat_config|get:calls=2,usec=8,usec_per_call=4.00\n# Keyspace\ndb2:keys=5,expires=1\n"
	info := map[string][]byte{"all": []byte(server + stats)}
	c := newInfoOnlyCollector(t, info)
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))

	poll := func() map[string][]string {
		t.Helper()
		collectMetrics(t, c)
		attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		values := make(map[string][]string)
		for _, action := range attempt.Plan().Actions {
			switch a := action.(type) {
			case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
				t.Fatalf("unexpected removal: %v", a)
			case chartengine.CreateChartAction:
				assert.Empty(t, a.Labels, "dimension identity must not become chart metadata")
			case chartengine.UpdateChartAction:
				for _, v := range a.Values {
					if !v.IsEmpty {
						values[a.ChartID] = append(values[a.ChartID], v.Name)
					}
				}
			}
		}
		require.NoError(t, attempt.Commit())
		return values
	}

	first := poll()
	names := map[string]bool{}
	for _, dims := range first {
		for _, d := range dims {
			names[d] = true
		}
	}
	assert.Equal(t, map[string]bool{"CONFIG|GET": true, "db2": true}, names)
	info["all"] = []byte(server)
	// Cross the metric store's series and descriptor retention windows.
	for range 25 {
		assert.Empty(t, poll())
	}
	info["all"] = []byte(server + stats)
	assert.Equal(t, first, poll())
}
