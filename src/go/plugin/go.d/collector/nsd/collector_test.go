// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package nsd

import (
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{Defaults: true})
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["nsd"], New().Config)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	c.Timeout = confopt.Duration(3 * time.Second)
	require.NoError(t, c.Init(t.Context()))
	assert.Equal(t, newNsdControlExec(3*time.Second, c.Logger), c.exec)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	data, err := os.ReadFile("testdata/stats.txt")
	require.NoError(t, err)
	c := newTestCollector(t, &mockNsdControl{data: data})
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	values := measuredStats(c)
	for name, want := range map[string]float64{
		"server_time.boot":     556,
		"server_num.queries":   1,
		"server_size.db.disk":  576,
		"server_size.db.mem":   920,
		"server_size.xfrd.mem": 1160464,
		"query_type_AAAA":      1,
		"query_opcode_QUERY":   1,
		"query_class_IN":       1,
		"answer_rcode_REFUSED": 1,
	} {
		assert.Equal(t, want, values[name], name)
	}
}

// Include explicit server zeros, but omit gaps and implicit breakdown zeros.
func measuredStats(c *Collector) map[string]float64 {
	values := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
		if !math.IsNaN(value) && (value != 0 || strings.HasPrefix(name, "server_")) {
			values[name] = value
		}
	})
	return values
}

func TestCollector_SparseStats(t *testing.T) {
	mock := &mockNsdControl{data: []byte("num.queries=1\ntime.boot=123.99\n")}
	c := newTestCollector(t, mock)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// A repeated field takes its last valid value. Only charted fields are published.
	mock.data = []byte(`num.queries=7
num.queries=9
invalid
num.queries=bad
num.udp=0
num.type.TYPE252=12
num.type.TYPE255=13
num.opcode.UPDATE=14
num.class.CH=15
num.rcode.BADVERS=16
num.type.UNKNOWN=99
server0.queries=88`)
	first := collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, map[string]float64{
		"server_num.queries":   9,
		"server_num.udp":       0,
		"query_type_TYPE252":   12,
		"query_type_TYPE255":   13,
		"query_opcode_UPDATE":  14,
		"query_class_CH":       15,
		"answer_rcode_BADVERS": 16,
	}, measuredStats(c))

	// A server can omit whole breakdowns. Their old values must turn into zeros,
	// while unreported server readings stay unavailable, even after long gaps.
	var dimensions int
	for _, action := range first.Actions {
		if _, ok := action.(chartengine.CreateDimensionAction); ok {
			dimensions++
		}
	}
	require.Positive(t, dimensions)
	mock.data = []byte("server0.queries=23\n")
	for range 12 {
		var gaps, zeros int
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			update, ok := action.(chartengine.UpdateChartAction)
			require.True(t, ok, "unexpected chart change %T", action)
			for _, value := range update.Values {
				if value.IsEmpty {
					gaps++
				} else {
					zeros++
					assert.Zero(t, value.Int64, value.Name)
				}
			}
		}
		assert.Equal(t, len(serverFields), gaps)
		assert.Equal(t, dimensions-gaps, zeros)
	}
	mock.data = []byte("time.boot=0.25\nnum.queries=0\n")
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		require.IsType(t, chartengine.UpdateChartAction{}, action)
	}
	assert.Equal(t, map[string]float64{"server_time.boot": 0, "server_num.queries": 0}, measuredStats(c))
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, test := range map[string]struct {
		data string
		err  error
		want string
	}{
		"command error":       {err: errors.New("command failed"), want: "command failed"},
		"empty response":      {want: "empty stats response"},
		"unexpected response": {data: "not stats\nnum.queries=invalid\n", want: "no metrics found"},
		"non-finite uptime":   {data: "time.boot=+Inf\n", want: "no metrics found"},
	} {
		t.Run(name, func(t *testing.T) {
			mock := &mockNsdControl{data: []byte(test.data), err: test.err}
			c := newTestCollector(t, mock)
			require.ErrorContains(t, c.Check(t.Context()), test.want)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.want)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)

			mock.data, mock.err = []byte("num.queries=42\n"), nil
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			assert.Equal(t, uint64(1), c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_CanceledDuringCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := newTestCollector(t, &mockNsdControl{data: []byte("num.queries=7\n"), cancel: cancel})
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func newTestCollector(t *testing.T, mock *mockNsdControl) *Collector {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.exec = mock
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

type mockNsdControl struct {
	data   []byte
	err    error
	cancel context.CancelFunc
}

func (m *mockNsdControl) stats() ([]byte, error) {
	if m.cancel != nil {
		m.cancel()
	}
	return m.data, m.err
}
