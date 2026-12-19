// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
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
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))
	assert.NotNil(t, c.dmsetup)
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.dmsetup = &mockDmsetup{
		data: deviceStatus,
	}
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		output  string
		wantErr bool
	}{
		"cache device":             {output: deviceStatus},
		"no cache devices":         {output: "", wantErr: true},
		"no device-mapper devices": {output: "No devices found\n", wantErr: true},
		"failed cache device":      {output: failedStatus},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &mockDmsetup{
				data: test.output,
			})
			if test.wantErr {
				assert.EqualError(t, c.Check(t.Context()), "no dm-cache devices found")
			} else {
				assert.NoError(t, c.Check(t.Context()))
			}
		})
	}
}

const (
	deviceStatus = "cache: 0 2404139008 cache 8 1/5 64 6/9 7 8 9 10 2 3 4 1 writeback 2 migration_threshold 2048 smq 0 rw -\n"
	failedStatus = "failed: 0 2404139008 cache Fail\n"
)

func newTestCollector(t *testing.T, dmsetup *mockDmsetup) *Collector {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.dmsetup = dmsetup
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

// Keep the same planner across polls, including changes to the native template set.
func newPoller(t *testing.T, c *Collector) func() chartengine.Plan {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	source, err := collectorapi.NewChartTemplateSource(c)
	require.NoError(t, err)
	_, err = source.Capture()
	require.NoError(t, err)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	return func() chartengine.Plan {
		t.Helper()
		cycle.BeginCycle()
		require.NoError(t, c.Collect(t.Context()))
		set, err := source.Capture()
		require.NoError(t, err)
		require.NoError(t, cycle.CommitCycleSuccess())
		reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
		attempt, err := engine.PreparePlanWithOptions(reader, chartengine.PlanOptions{
			TemplateSet: set,
		})
		require.NoError(t, err)
		plan := attempt.Plan()
		require.NoError(t, attempt.Commit())
		return plan
	}
}

func TestCollector_Collect(t *testing.T) {
	data, err := os.ReadFile("testdata/dmsetup-status-cache.txt")
	require.NoError(t, err)
	c := newTestCollector(t, &mockDmsetup{
		data: string(data) + deviceStatus,
	})

	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	want := make(map[string]float64)
	add := func(device string, values map[string]float64) {
		for metric, v := range values {
			want[fmt.Sprintf(`device_%x.%s{device=%q}`, device, metric, device)] = v
		}
	}
	add("cache", map[string]float64{
		"cache_free_bytes":    3 * 32768,
		"cache_used_bytes":    6 * 32768,
		"metadata_free_bytes": 4 * 4096,
		"metadata_used_bytes": 4096,
		"dirty_bytes":         4 * 32768,
		"read_hits":           7,
		"read_misses":         8,
		"write_hits":          9,
		"write_misses":        10,
		"demotions_bytes":     2 * 32768,
		"promotions_bytes":    3 * 32768,
	})
	for _, device := range []string{"vg_raid1_md21-media", "vg_raid2_md22-media"} {
		add(device, map[string]float64{
			"cache_free_bytes":    1252402397184,
			"cache_used_bytes":    396412059648,
			"metadata_free_bytes": 32243712,
			"metadata_used_bytes": 9699328,
			"dirty_bytes":         0,
			"read_hits":           82870357,
			"read_misses":         5499462,
			"write_hits":          26280342,
			"write_misses":        8017854,
			"demotions_bytes":     0,
			"promotions_bytes":    48035266560,
		})
	}
	assert.Equal(t, want, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_FailedReport(t *testing.T) {
	tests := map[string]mockDmsetup{
		"command failure":     {err: errors.New("dmsetup failed")},
		"malformed line":      {data: deviceStatus + "another: 0 42 cache"},
		"unparsable counters": {data: strings.Replace(deviceStatus, "1/5", "1/bad", 1)},
	}
	for name, report := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &report)
			require.Error(t, c.Check(t.Context()))

			c.dmsetup = &mockDmsetup{
				data: deviceStatus,
			}
			poll := newPoller(t, c)
			initial := poll()
			before := c.MetricStore().Read().CollectMeta()

			c.dmsetup = &report
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			after := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
			assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)

			c.dmsetup = &mockDmsetup{
				data: deviceStatus,
			}
			recovered := poll()
			assert.ElementsMatch(t, chartUpdates(initial), chartUpdates(recovered))
		})
	}
}

func TestCollector_FailedCache(t *testing.T) {
	dmsetup := &mockDmsetup{
		data: deviceStatus + strings.Replace(deviceStatus, "cache:", "failed:", 1),
	}
	c := newTestCollector(t, dmsetup)
	poll := newPoller(t, c)
	first := poll()
	failedCharts := make(map[string]bool)
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["device"] == "failed" {
			failedCharts[a.ChartID] = true
		}
	}
	require.NotEmpty(t, failedCharts)

	// The healthy device keeps its values. The failed one reports only its state: its other charts get no values,
	// which the Agent shows as gaps, and stay for longer than the default chart expiry.
	dmsetup.data = deviceStatus + failedStatus
	var failed chartengine.Plan
	for range 10 {
		failed = poll()
		assert.Empty(t, removedChartIDs(failed))
	}
	healthy := make(map[string]chartengine.UpdateChartAction)
	for _, a := range chartUpdates(first) {
		if !failedCharts[a.ChartID] {
			healthy[a.ChartID] = a
		}
	}
	var failedUpdates []chartengine.UpdateChartAction
	for _, a := range chartUpdates(failed) {
		if failedCharts[a.ChartID] {
			failedUpdates = append(failedUpdates, a)
		} else {
			assert.Equal(t, healthy[a.ChartID], a)
		}
	}
	assert.Len(t, healthy, len(chartUpdates(failed))-len(failedUpdates))
	wantValues := make(map[string]int64)
	for _, state := range cacheStates {
		wantValues[state] = 0
	}
	wantValues[string(stateFail)] = 1
	gotValues := make(map[string]int64)
	for _, a := range failedUpdates {
		for _, value := range a.Values {
			gotValues[value.Name] = value.Int64
		}
	}
	assert.Equal(t, wantValues, gotValues)

	dmsetup.data = deviceStatus + strings.Replace(deviceStatus, "cache:", "failed:", 1)
	assert.ElementsMatch(t, chartUpdates(first), chartUpdates(poll()))
}

func TestCollector_StateChangeLog(t *testing.T) {
	statusLines := map[cacheState]string{
		stateReadWrite:  deviceStatus,
		stateNeedsCheck: strings.Replace(deviceStatus, " rw -", " ro needs_check", 1),
		stateFail:       strings.Replace(failedStatus, "failed:", "cache:", 1),
	}
	other := strings.Replace(deviceStatus, "cache:", "other:", 1)

	tests := map[string]struct {
		polls    []cacheState // the state of device "cache" at each poll; empty when the poll does not report it
		wantLogs []string
	}{
		"healthy": {
			polls: []cacheState{stateReadWrite, stateReadWrite},
		},
		"failed and back without deactivation": {
			polls:    []cacheState{stateReadWrite, stateFail, stateFail, stateReadWrite},
			wantLogs: []string{"warn fail", "info read_write"},
		},
		"failed at the first poll": {
			polls:    []cacheState{stateFail, stateReadWrite},
			wantLogs: []string{"warn fail", "info read_write"},
		},
		"from one failed state to another": {
			polls:    []cacheState{stateNeedsCheck, stateFail},
			wantLogs: []string{"warn needs_check", "warn fail"},
		},
		"repaired after deactivation": {
			polls:    []cacheState{stateFail, "", stateReadWrite},
			wantLogs: []string{"warn fail"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dmsetup := &mockDmsetup{}
			c := newTestCollector(t, dmsetup)
			var log bytes.Buffer
			c.Logger = logger.NewWithWriter(&log)
			poll := newPoller(t, c)
			for _, state := range test.polls {
				dmsetup.data = other + statusLines[state]
				poll()
			}
			assert.Equal(t, test.wantLogs, stateChangeLogs(log.String()))
		})
	}
}

func TestCollector_Cancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := newTestCollector(t, &mockDmsetup{
		data:     deviceStatus,
		onStatus: cancel,
	})
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
}

func TestCollector_DeviceLifecycle(t *testing.T) {
	dmsetup := &mockDmsetup{}
	c := newTestCollector(t, dmsetup)
	poll := newPoller(t, c)
	require.Error(t, c.Check(t.Context()))

	// Removing "cache" must leave "cache_backup" alone despite the shared prefix.
	backup := strings.Replace(deviceStatus, "cache:", "cache_backup:", 1)
	dmsetup.data = deviceStatus + backup
	require.NoError(t, c.Check(t.Context()))
	first := poll()
	byDevice := make(map[string][]string)
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			device := a.Labels["device"]
			byDevice[device] = append(byDevice[device], a.ChartID)
		}
	}
	charts, err := collecttest.ChartTemplateCharts(chartTemplateYAML)
	require.NoError(t, err)
	require.Len(t, byDevice["cache"], len(charts))
	require.Len(t, byDevice["cache_backup"], len(charts))

	dmsetup.data = backup
	one := poll()
	assert.ElementsMatch(t, byDevice["cache"], removedChartIDs(one))
	assert.ElementsMatch(t, byDevice["cache_backup"], updatedChartIDs(one))

	dmsetup.data = "No devices found\n"
	empty := poll()
	assert.ElementsMatch(t, byDevice["cache_backup"], removedChartIDs(empty))
	assert.Empty(t, chartUpdates(empty))
	assert.Empty(t, poll().Actions)

	dmsetup.data = deviceStatus + backup
	returned := poll()
	assert.ElementsMatch(t, first.Actions, returned.Actions)
}

func TestCollector_ConflictingDeviceNames(t *testing.T) {
	dotted := strings.Replace(deviceStatus, "cache:", "vg.cache:", 1)
	underscored := strings.Replace(deviceStatus, "cache:", "vg_cache:", 1)
	dotted = strings.Replace(dotted, "7 8", "10 8", 1)
	underscored = strings.Replace(underscored, "7 8", "100010 8", 1)
	dmsetup := &mockDmsetup{
		data: dotted,
	}
	c := newTestCollector(t, dmsetup)
	poll := newPoller(t, c)
	first := poll()
	firstIDs := updatedChartIDs(first)
	require.NotEmpty(t, firstIDs)

	// A label update on the same chart would carry counters across devices.
	dmsetup.data = underscored
	next := poll()
	nextIDs := updatedChartIDs(next)
	require.Len(t, nextIDs, len(firstIDs))
	for _, id := range firstIDs {
		require.NotContains(t, nextIDs, id)
	}
	assert.ElementsMatch(t, firstIDs, removedChartIDs(next))

	// Both devices keep their own charts regardless of the row order.
	dmsetup.data = underscored + dotted
	both := poll()
	want := append(chartUpdates(first), chartUpdates(next)...)
	assert.ElementsMatch(t, want, chartUpdates(both))
	templates := c.ChartTemplateSet()
	dmsetup.data = dotted + underscored
	reordered := poll()
	assert.ElementsMatch(t, want, chartUpdates(reordered))
	assert.Same(t, templates, c.ChartTemplateSet())
}

var stateChangeLogRe = regexp.MustCompile(`level=(\w+) .*cache state is \\"(\w+)\\"`)

// stateChangeLogs returns the level and the state of each logged state change.
func stateChangeLogs(log string) []string {
	var logs []string
	for _, match := range stateChangeLogRe.FindAllStringSubmatch(log, -1) {
		logs = append(logs, match[1]+" "+match[2])
	}
	return logs
}

func chartUpdates(plan chartengine.Plan) []chartengine.UpdateChartAction {
	var updates []chartengine.UpdateChartAction
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok {
			updates = append(updates, a)
		}
	}
	return updates
}

func updatedChartIDs(plan chartengine.Plan) []string {
	var ids []string
	for _, a := range chartUpdates(plan) {
		ids = append(ids, a.ChartID)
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

type mockDmsetup struct {
	data     string
	err      error
	onStatus func()
}

func (m *mockDmsetup) cacheStatus() ([]byte, error) {
	if m.onStatus != nil {
		m.onStatus()
	}
	return []byte(m.data), m.err
}
