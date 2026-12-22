// SPDX-License-Identifier: GPL-3.0-or-later

package exim

import (
	"bufio"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	json, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yaml, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), json, yaml)
}

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)

	c := New()
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["exim"], c.Config)
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
	collecttest.NewChartEngine(t, c)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	assert.NotNil(t, c.exec)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		output string
		want   float64
	}{
		"empty queue":     {output: "0\n", want: 0},
		"queued messages": {output: "99", want: 99},
		"first line":      {output: " 42 \r\n100\n", want: 42},
		"longest line":    {output: strings.Repeat(" ", bufio.MaxScanTokenSize-2) + "7\n", want: 7},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			exec := &mockEximExec{output: "3\n"}
			c := newTestCollector(t, exec)
			require.NoError(t, c.Check(t.Context()))
			_, ok := c.MetricStore().Read().Value("emails", nil)
			assert.False(t, ok, "detection published a measurement")

			exec.output = test.output
			require.NoError(t, collectCycle(t, c, t.Context()))
			assert.Equal(t, 2, exec.calls)
			reader := c.MetricStore().Read()
			value, ok := reader.Value("emails", nil)
			require.True(t, ok)
			assert.Equal(t, test.want, value)
			meta, ok := reader.SeriesMeta("emails", nil)
			require.True(t, ok)
			assert.Equal(t, metrix.MetricKindGauge, meta.Kind)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_QueueErrors(t *testing.T) {
	tests := map[string]struct {
		output string
		err    error
	}{
		"command failed": {output: "0\n", err: errors.New("command failed")},
		"empty response": {},
		"invalid count":  {output: "not a count\n"},
		"overflow":       {output: "9223372036854775808\n"},
		"oversized line": {output: strings.Repeat(" ", bufio.MaxScanTokenSize-1) + "7\n"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			exec := &mockEximExec{output: "9\n"}
			c := newTestCollector(t, exec)
			require.NoError(t, collectCycle(t, c, t.Context()))

			exec.output, exec.err = test.output, test.err
			require.Error(t, c.Check(t.Context()))
			require.Error(t, collectCycle(t, c, t.Context()))
			_, ok := c.MetricStore().Read().Value("emails", nil)
			assert.False(t, ok, "failed poll reported a queue length")

			exec.output, exec.err = "0\n", nil
			require.NoError(t, collectCycle(t, c, t.Context()))
			value, ok := c.MetricStore().Read().Value("emails", nil)
			require.True(t, ok)
			assert.Zero(t, value)
		})
	}
}

func TestCollector_Cancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	exec := &mockEximExec{
		output:  "1\n",
		onCount: cancel,
	}
	c := newTestCollector(t, exec)
	require.ErrorIs(t, collectCycle(t, c, ctx), context.Canceled)
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Equal(t, 1, exec.calls)
}

func newTestCollector(t *testing.T, exec eximBinary) *Collector {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.exec = exec
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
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
	require.NoError(t, cycle.CommitCycleSuccess())
	return nil
}

type mockEximExec struct {
	output  string
	err     error
	onCount func()
	calls   int
}

func (m *mockEximExec) countMessagesInQueue() ([]byte, error) {
	m.calls++
	if m.onCount != nil {
		m.onCount()
	}
	return []byte(m.output), m.err
}
