// SPDX-License-Identifier: GPL-3.0-or-later

package zookeeper

import (
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readFile(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestArtifacts(t *testing.T) {
	// The configuration form supplies a retry interval even when file jobs have none.
	collecttest.AssertConfigSchemaDefaults(
		t,
		collectorapi.DefaultRegistry["zookeeper"],
		New().Config,
		"autodetection_retry",
	)
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), template, nil)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		config  Config
		wantErr bool
	}{
		"defaults":   {config: New().Config},
		"no address": {wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = tc.config
			if tc.wantErr {
				assert.Error(t, c.Init(t.Context()))
			} else {
				assert.NoError(t, c.Init(t.Context()))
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
	c := newTestCollector(t, string(readFile(t, "testdata/v3.9/mntr.txt")))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assert.Equal(t, map[string]float64{
		"zk_approximate_data_size":      44,
		"zk_auth_failed_count":          0,
		"zk_avg_latency":                0,
		"zk_connection_drop_count":      0,
		"zk_connection_rejected":        0,
		"zk_ephemerals_count":           0,
		"zk_global_sessions":            0,
		"zk_max_file_descriptor_count":  1048576,
		"zk_max_latency":                0,
		"zk_min_latency":                0,
		"zk_num_alive_connections":      1,
		"zk_open_file_descriptor_count": 77,
		"zk_outstanding_requests":       0,
		"zk_packets_received":           452,
		"zk_packets_sent":               1353,
		"zk_server_state_follower":      0,
		"zk_server_state_leader":        0,
		"zk_server_state_observer":      0,
		"zk_server_state_standalone":    1,
		"zk_stale_requests":             0,
		"zk_stale_requests_dropped":     0,
		"zk_throttled_ops":              0,
		"zk_uptime":                     488,
		"zk_watch_count":                0,
		"zk_znode_count":                5,
	}, readings(c))
	assert.Equal(t, []float64{1048576}, variableValues(plan))
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		reply string
		err   error
	}{
		"mntr disabled": {reply: string(readFile(t, "testdata/mntr_notinwhitelist.txt"))},
		"empty":         {},
		"single line":   {reply: "zk_uptime 1000"},
		"unsupported or malformed": {
			reply: "zk_version 3.9.3\nzk_unknown 42\nzk_uptime bad\nzk_watch_count 2 extra\nznode_count 1",
		},
		"extra fields": {
			reply: "zk_server_state\tleader extra\nzk_watch_count\t2\t3\nzk_packets_sent 3\t4",
		},
		"non-finite or out of range": {
			reply: "zk_avg_latency 1e308\nzk_uptime NaN\nzk_packets_sent +Inf\nzk_max_file_descriptor_count 1e20",
		},
		"fetch failed": {err: errors.New("connection failed")},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, "zk_uptime 1000\nzk_watch_count 1")
			engine := collecttest.NewChartEngine(t, c)
			collecttest.CollectPlan(t, c, engine)
			success := c.MetricStore().Read().CollectMeta().LastSuccessSeq

			c.fetcher = mockFetcher{
				reply: tc.reply,
				err:   tc.err,
			}
			require.Error(t, c.Check(t.Context()))
			require.Error(t, collectFailure(t, t.Context(), c))
			assert.Empty(t, readings(c))
			assert.Equal(t, success, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

			c.fetcher = mockFetcher{
				reply: "zk_uptime 2500\n  zk_packets_sent \t\t 0  ",
			}
			collecttest.CollectPlan(t, c, engine)
			assert.Equal(t, map[string]float64{"zk_uptime": 2, "zk_packets_sent": 0}, readings(c))
		})
	}
}

func TestCollector_CanceledFetch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := newTestCollector(t, "")
	c.fetcher = mockFetcher{
		reply:   "zk_uptime 1000\nzk_watch_count 1",
		onFetch: cancel,
	}
	require.ErrorIs(t, collectFailure(t, ctx, c), context.Canceled)
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Empty(t, readings(c))
}

func TestCollector_PartialReply(t *testing.T) {
	const partial = `  zk_avg_latency    1.2349
zk_min_latency 0.125
zk_max_latency 3.5
zk_uptime 1999
zk_packets_sent 41
zk_packets_sent bad
zk_packets_received 0
zk_max_file_descriptor_count NaN
zk_watch_count 2 extra
zk_unknown 1
zk_ephemerals_count bad
zk_znode_count 2
zk_znode_count 7`
	c := newTestCollector(t, partial)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	first := collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, map[string]float64{
		"zk_avg_latency":      1234,
		"zk_min_latency":      125,
		"zk_max_latency":      3500,
		"zk_uptime":           1,
		"zk_packets_sent":     41,
		"zk_packets_received": 0,
		"zk_znode_count":      7,
	}, readings(c))
	assert.Empty(t, variableValues(first))

	// A partial first reply must already define all the dimensions of a complete reply.
	c.fetcher = mockFetcher{
		reply: string(readFile(t, "testdata/v3.9/mntr.txt")),
	}
	full := collecttest.CollectPlan(t, c, engine)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	for _, action := range full.Actions {
		assert.Equal(t, chartengine.ActionUpdateChart, action.Kind())
	}
	assert.Equal(t, []float64{1048576}, variableValues(full))

	// Only the limit was reported. All chart dimensions must be gaps, including the previous server role.
	c.fetcher = mockFetcher{
		reply: "zk_max_file_descriptor_count 4096\nzk_version 3.9.3",
	}
	limit := collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, []float64{4096}, variableValues(limit))
	assert.Len(t, limit.Actions, len(full.Actions))
	for _, action := range limit.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		require.True(t, ok)
		for _, value := range update.Values {
			assert.True(t, value.IsEmpty, "%s.%s", update.ChartID, value.Name)
		}
	}

	c.fetcher = mockFetcher{
		reply: partial,
	}
	assert.Empty(t, variableValues(collecttest.CollectPlan(t, c, engine)))
}

func TestCollector_ServerState(t *testing.T) {
	for _, role := range []string{"leader", "follower", "observer", "standalone", "unknown"} {
		t.Run(role, func(t *testing.T) {
			c := newTestCollector(t, "zk_version 3.9.3\nzk_server_state "+role)
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			want := map[string]float64{
				"zk_server_state_leader":     0,
				"zk_server_state_follower":   0,
				"zk_server_state_observer":   0,
				"zk_server_state_standalone": 0,
			}
			if role != "unknown" {
				want["zk_server_state_"+role] = 1
			}
			assert.Equal(t, want, readings(c))
		})
	}
}

func newTestCollector(t *testing.T, reply string) *Collector {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	c.fetcher = mockFetcher{
		reply: reply,
	}
	return c
}

func collectFailure(t *testing.T, ctx context.Context, c *Collector) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	return c.Collect(ctx)
}

func readings(c *Collector) map[string]float64 {
	values := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
		if !math.IsNaN(value) {
			values[name] = value
		}
	})
	return values
}

func variableValues(plan chartengine.Plan) []float64 {
	var values []float64
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, variable := range update.Variables {
				values = append(values, variable.Value)
			}
		}
	}
	return values
}

type mockFetcher struct {
	reply   string
	err     error
	onFetch func()
}

func (m mockFetcher) fetch(command string) ([]string, error) {
	if command != "mntr" {
		return nil, errors.New("unexpected command")
	}
	if m.onFetch != nil {
		m.onFetch()
	}
	if m.err != nil || m.reply == "" {
		return nil, m.err
	}
	return strings.Split(strings.TrimSuffix(m.reply, "\n"), "\n"), nil
}
