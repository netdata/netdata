// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	json, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yaml, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), json, yaml)

	creator, ok := collectorapi.DefaultRegistry.Lookup("dmcache")
	require.True(t, ok)
	require.NotNil(t, creator.CreateV2)
	collecttest.AssertConfigSchemaDefaults(t, creator, New().Config)
}

func TestCollector_ChartTemplate(t *testing.T) {
	c := New()
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))
	assert.NotNil(t, c.exec)
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.exec = &mockDmsetupExec{data: deviceStatus}
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

const deviceStatus = "cache: 0 2404139008 cache 8 1/5 64 6/9 7 8 9 10 2 3 4\n"

func TestCollector_Collect(t *testing.T) {
	data, err := os.ReadFile("testdata/dmsetup-status-cache.txt")
	require.NoError(t, err)
	c := New()
	c.exec = &mockDmsetupExec{data: string(data) + deviceStatus}
	t.Cleanup(func() { c.Cleanup(t.Context()) })

	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	want := map[string]float64{
		`cache_free_bytes{device="cache"}`:    3 * 32768,
		`cache_used_bytes{device="cache"}`:    6 * 32768,
		`metadata_free_bytes{device="cache"}`: 4 * 4096,
		`metadata_used_bytes{device="cache"}`: 4096,
		`dirty_bytes{device="cache"}`:         4 * 32768,
		`read_hits{device="cache"}`:           7,
		`read_misses{device="cache"}`:         8,
		`write_hits{device="cache"}`:          9,
		`write_misses{device="cache"}`:        10,
		`demotions_bytes{device="cache"}`:     2 * 32768,
		`promotions_bytes{device="cache"}`:    3 * 32768,
	}
	for _, device := range []string{"vg_raid1_md21-media", "vg_raid2_md22-media"} {
		suffix := fmt.Sprintf(`{device=%q}`, device)
		want["cache_free_bytes"+suffix] = 1252402397184
		want["cache_used_bytes"+suffix] = 396412059648
		want["metadata_free_bytes"+suffix] = 32243712
		want["metadata_used_bytes"+suffix] = 9699328
		want["dirty_bytes"+suffix] = 0
		want["read_hits"+suffix] = 82870357
		want["read_misses"+suffix] = 5499462
		want["write_hits"+suffix] = 26280342
		want["write_misses"+suffix] = 8017854
		want["demotions_bytes"+suffix] = 0
		want["promotions_bytes"+suffix] = 48035266560
	}
	assert.Equal(t, want, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_FailedReport(t *testing.T) {
	tests := map[string]mockDmsetupExec{
		"command failure":   {err: errors.New("dmsetup failed")},
		"unexpected output": {data: "unexpected output"},
		"bad block count":   {data: strings.Replace(deviceStatus, "1/5", "1/bad", 1)},
		"incomplete report": {data: deviceStatus + "another: 0 42 cache"},
		"scanner error":     {data: deviceStatus + strings.Repeat("x", bufio.MaxScanTokenSize+1)},
	}
	for name, report := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = &report
			require.Error(t, c.Check(t.Context()))

			c.exec = &mockDmsetupExec{data: deviceStatus}
			engine := collecttest.NewChartEngine(t, c)
			initial := collecttest.CollectPlan(t, c, engine)
			before := c.MetricStore().Read().CollectMeta()

			c.exec = &report
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			after := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
			assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)

			c.exec = &mockDmsetupExec{data: deviceStatus}
			recovered := collecttest.CollectPlan(t, c, engine)
			assert.ElementsMatch(t, chartUpdates(initial), chartUpdates(recovered))
		})
	}
}

func TestCollector_Cancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := New()
	c.exec = &mockDmsetupExec{data: deviceStatus, onStatus: cancel}
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
}

func TestCollector_DeviceLifecycle(t *testing.T) {
	c := New()
	exec := &mockDmsetupExec{}
	c.exec = exec
	engine := collecttest.NewChartEngine(t, c)
	require.Error(t, c.Check(t.Context()))

	// Removing "cache" must leave "cache_backup" alone despite the shared prefix.
	backup := strings.Replace(deviceStatus, "cache:", "cache_backup:", 1)
	exec.data = deviceStatus + backup
	require.NoError(t, c.Check(t.Context()))
	first := collecttest.CollectPlan(t, c, engine)
	byDevice := make(map[string][]string)
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			device := a.Labels["device"]
			byDevice[device] = append(byDevice[device], a.ChartID)
		}
	}
	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	require.Len(t, byDevice["cache"], len(charts))
	require.Len(t, byDevice["cache_backup"], len(charts))

	exec.data = backup
	one := collecttest.CollectPlan(t, c, engine)
	assert.ElementsMatch(t, byDevice["cache"], removedChartIDs(one))
	assert.ElementsMatch(t, byDevice["cache_backup"], chartUpdates(one))

	exec.data = " \n"
	empty := collecttest.CollectPlan(t, c, engine)
	assert.ElementsMatch(t, byDevice["cache_backup"], removedChartIDs(empty))
	assert.Empty(t, chartUpdates(empty))
	assert.Empty(t, collecttest.CollectPlan(t, c, engine).Actions)

	exec.data = deviceStatus + backup
	returned := collecttest.CollectPlan(t, c, engine)
	assert.ElementsMatch(t, first.Actions, returned.Actions)
}

func TestCollector_ConflictingDeviceNames(t *testing.T) {
	dotted := strings.Replace(deviceStatus, "cache:", "vg.cache:", 1)
	underscored := strings.Replace(deviceStatus, "cache:", "vg_cache:", 1)
	exec := &mockDmsetupExec{data: dotted}
	single := New()
	single.exec = exec
	want := collecttest.CollectPlan(t, single, collecttest.NewChartEngine(t, single))
	require.NotEmpty(t, want.Actions)

	c := New()
	c.exec = exec
	exec.data = dotted + underscored
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// A different row order must not switch devices or sum their readings.
	exec.data = underscored + dotted
	got := collecttest.CollectPlan(t, c, engine)
	assert.ElementsMatch(t, want.Actions, got.Actions)

	// Once the first device disappears the remaining one supplies the readings.
	exec.data = underscored
	replacement := collecttest.CollectPlan(t, c, engine)
	var relabeled []string
	for _, action := range replacement.Actions {
		if a, ok := action.(chartengine.UpdateChartLabelsAction); ok {
			assert.Equal(t, "vg_cache", a.Labels["device"])
			relabeled = append(relabeled, a.ChartID)
		}
	}
	assert.ElementsMatch(t, chartUpdates(want), relabeled)
	assert.ElementsMatch(t, relabeled, chartUpdates(replacement))
}

func chartUpdates(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok {
			ids = append(ids, a.ChartID)
		}
	}
	return ids
}

func removedChartIDs(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok {
			ids = append(ids, a.ChartID)
		}
	}
	return ids
}

type mockDmsetupExec struct {
	data     string
	err      error
	onStatus func()
}

func (m *mockDmsetupExec) cacheStatus() ([]byte, error) {
	if m.onStatus != nil {
		m.onStatus()
	}
	return []byte(m.data), m.err
}
