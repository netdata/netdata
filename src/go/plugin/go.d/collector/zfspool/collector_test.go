// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"context"
	"errors"
	"fmt"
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

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataZpoolList, _                  = os.ReadFile("testdata/zpool-list.txt")
	dataZpoolListWithVdev, _          = os.ReadFile("testdata/zpool-list-vdev.txt")
	dataZpoolListWithVdevLogsCache, _ = os.ReadFile("testdata/zpool-list-vdev-logs-cache.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,

		"dataZpoolList":                  dataZpoolList,
		"dataZpoolListWithVdev":          dataZpoolListWithVdev,
		"dataZpoolListWithVdevLogsCache": dataZpoolListWithVdevLogsCache,
	} {
		require.NotEmpty(t, data, name)
	}
}

func TestParseZpoolListVdevOutput(t *testing.T) {
	got, err := parseZpoolListVdevOutput(dataZpoolListWithVdevLogsCache)
	require.NoError(t, err)
	want := []vdevEntry{
		{
			name:   "mirror-0",
			health: "online",
			vdev:   "rpool/mirror-0",
			level:  2,
		},
		{
			name:   "sdc2",
			health: "online",
			vdev:   "rpool/mirror-0/sdc2",
			level:  4,
		},
		{
			name:   "sdd2",
			health: "online",
			vdev:   "rpool/mirror-0/sdd2",
			level:  4,
		},
		{
			name:   "logs",
			health: "-",
			vdev:   "rpool/logs",
			level:  0,
		},
		{
			name:   "mirror-1",
			health: "degraded",
			vdev:   "rpool/logs/mirror-1",
			level:  2,
		},
		{
			name:   "sdb1",
			health: "online",
			vdev:   "rpool/logs/mirror-1/sdb1",
			level:  4,
		},
		{
			name:   "14807975228228307538",
			health: "unavail",
			vdev:   "rpool/logs/mirror-1/14807975228228307538",
			level:  4,
		},
		{
			name:   "cache",
			health: "-",
			vdev:   "rpool/cache",
			level:  0,
		},
		{
			name:   "sdb2",
			health: "online",
			vdev:   "rpool/cache/sdb2",
			level:  2,
		},
		{
			name:   "wwn-0x500151795954c095-part2",
			health: "unavail",
			vdev:   "rpool/cache/wwn-0x500151795954c095-part2",
			level:  2,
		},
	}
	assert.Equal(t, want, got)
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	for name, path := range map[string]string{
		"empty binary path": "",
		"binary not found":  "zpool!!!",
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.BinaryPath = path
			assert.Error(t, c.Init(t.Context()))
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	New().Cleanup(t.Context())
	c := newTestCollector(t, fixtureCLI(dataZpoolListWithVdev))
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	for name, test := range map[string]struct {
		data   []byte
		states map[string]string
	}{
		"mirror": {
			data: dataZpoolListWithVdev,
			states: map[string]string{
				"mirror-0":           "online",
				"mirror-0/nvme2n1p3": "online",
				"mirror-0/nvme0n1p3": "online",
			},
		},
		"logs and cache": {
			data: dataZpoolListWithVdevLogsCache,
			states: map[string]string{
				"mirror-0":                           "online",
				"mirror-0/sdc2":                      "online",
				"mirror-0/sdd2":                      "online",
				"logs/mirror-1":                      "degraded",
				"logs/mirror-1/sdb1":                 "online",
				"logs/mirror-1/14807975228228307538": "unavail",
				"cache/sdb2":                         "online",
				"cache/wwn-0x500151795954c095-part2": "unavail",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, fixtureCLI(test.data))
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			poll := newPoller(t, c)
			set := c.ChartTemplateSet()
			poll()
			assert.Same(t, set, c.ChartTemplateSet())
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

			want := map[string]string{"rpool": "online", "zion": "faulted"}
			for path, state := range test.states {
				want["rpool/"+path] = state
				want["zion/"+path] = state
			}
			assert.Equal(t, want, activeStates(t, c))
			for _, pool := range []string{"rpool", "zion"} {
				point, ok := c.MetricStore().
					Read().
					MeasureSet(fmt.Sprintf("pool_%x.space", pool), metrix.Labels{
						"pool": pool,
					})
				require.True(t, ok)
				if pool == "zion" {
					for _, v := range point.Values {
						assert.True(t, math.IsNaN(v))
					}
				} else {
					assert.Equal(t, []float64{12240656794, 9051643576, 42, 33}, point.Values)
				}
			}
		})
	}
}

func TestCollector_FailedPoolList(t *testing.T) {
	for name, test := range map[string]mockZpoolCLIExec{
		"command":        {listErr: errors.New("list failed")},
		"empty":          {},
		"missing header": {listData: []byte("not a table")},
		"missing column": {listData: []byte("NAME HEALTH\ntank")},
		"truncated":      {listData: []byte("NAME HEALTH\ntank ONLINE\n" + strings.Repeat("x", 70000))},
	} {
		t.Run(name, func(t *testing.T) {
			cli := fixtureCLI(dataZpoolListWithVdev)
			c := newTestCollector(t, cli)
			poll := newPoller(t, c)
			poll()
			before := c.MetricStore().Read().CollectMeta()
			*cli = test
			require.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			after := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
			assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)
		})
	}
}

func TestCollector_VdevFailure(t *testing.T) {
	for name, test := range map[string]mockZpoolCLIExec{
		"command":   {vdevErr: errors.New("vdev list failed")},
		"malformed": {vdevData: []byte("invalid")},
		"pool only": {vdevData: []byte("NAME HEALTH\nrpool ONLINE")},
	} {
		t.Run(name, func(t *testing.T) {
			cli := fixtureCLI(dataZpoolListWithVdev)
			c := newTestCollector(t, cli)
			require.NoError(t, c.Check(t.Context()))
			poll := newPoller(t, c)
			test.listData = dataZpoolList
			*cli = test
			require.Error(t, c.Check(t.Context()))

			// A failed first poll must retain the vdevs seen during detection,
			// without repeating their readings or expiring their charts.
			vdevIDs := make(map[string]bool)
			for i := range 7 {
				plan := poll()
				for _, action := range plan.Actions {
					switch a := action.(type) {
					case chartengine.CreateChartAction:
						if a.Labels["vdev"] != "" {
							vdevIDs[a.ChartID] = true
						}
					case chartengine.RemoveChartAction:
						t.Fatalf("retired %s on incomplete scan", a.ChartID)
					}
				}
				require.NotEmpty(t, vdevIDs)
				assertVdevUpdates(t, plan, vdevIDs, true)
				assert.Equal(
					t,
					map[string]string{"rpool": "online", "zion": "faulted"},
					activeStates(t, c),
					"poll %d",
					i,
				)
			}
			*cli = *fixtureCLI(dataZpoolListWithVdev)
			assertVdevUpdates(t, poll(), vdevIDs, false)
		})
	}
}

func assertVdevUpdates(t *testing.T, plan chartengine.Plan, ids map[string]bool, gap bool) {
	t.Helper()
	got := make(map[string]bool)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok && ids[a.ChartID] {
			got[a.ChartID] = true
			require.NotEmpty(t, a.Values)
			for _, v := range a.Values {
				assert.Equal(t, gap, v.IsEmpty, "%s %s", a.ChartID, v.Name)
			}
		}
	}
	assert.Equal(t, ids, got)
}

func TestCollector_PartialScan(t *testing.T) {
	cli := fixtureCLI([]byte("NAME HEALTH\nrpool ONLINE\n  disk DEGRADED"))
	c := newTestCollector(t, cli)
	require.NoError(t, c.Check(t.Context()))
	poll := newPoller(t, c)
	poll()

	// Pool iteration order is unspecified. Fail the second call, whichever pool it is for.
	var first string
	cli.vdevData = []byte("NAME HEALTH\nrpool ONLINE\n  disk ONLINE")
	cli.onVdev = func(pool string) {
		if first == "" {
			first = pool
		} else {
			cli.vdevErr = errors.New("second list failed")
		}
	}
	poll()
	assert.Equal(t, map[string]string{
		"rpool":         "online",
		"zion":          "faulted",
		first + "/disk": "online",
	}, activeStates(t, c))
}

func TestCollector_UnknownHealthAndPartialSpace(t *testing.T) {
	cli := &mockZpoolCLIExec{
		listData: []byte("NAME ALLOC FREE FRAG CAP HEALTH\nrpool 0 - 4.9 0.7 UNKNOWN"),
		vdevData: []byte("NAME HEALTH\nrpool UNKNOWN\n  disk UNKNOWN"),
	}
	c := newTestCollector(t, cli)
	poll := newPoller(t, c)
	poll()
	got := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		if strings.Contains(name, ".space_") {
			field, _ := labels.Get(metrix.MeasureSetFieldLabel)
			got[field] = value
		} else {
			assert.Zero(t, value)
		}
	})
	assert.True(t, math.IsNaN(got["free"]))
	delete(got, "free")
	assert.Equal(t, map[string]float64{"used": 0, "fragmentation": 4, "utilization": 0}, got)
}

func TestCollector_AbortedInventoryChange(t *testing.T) {
	cli := fixtureCLI(dataZpoolListWithVdev)
	c := newTestCollector(t, cli)
	poll := newPoller(t, c)
	initial := poll()
	ids := make(map[string]bool)
	for _, action := range initial.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["vdev"] != "" {
			ids[a.ChartID] = true
		}
	}
	require.NotEmpty(t, ids)

	// The runtime can abort after Collect returns, before the new membership is committed.
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cli.vdevData = []byte("NAME HEALTH\nrpool ONLINE\n  new-disk ONLINE")
	cycle.BeginCycle()
	require.NoError(t, c.Collect(t.Context()))
	cycle.AbortCycle()

	cli.vdevErr = errors.New("list failed")
	plan := poll()
	assertVdevUpdates(t, plan, ids, true)
	for _, action := range plan.Actions {
		assert.NotEqual(t, chartengine.ActionCreateChart, action.Kind())
		assert.NotEqual(t, chartengine.ActionRemoveChart, action.Kind())
	}
}

func TestCollector_IdentityAndRemoval(t *testing.T) {
	cli := &mockZpoolCLIExec{
		listData: []byte("NAME HEALTH\ntank ONLINE\ntank.one DEGRADED\ntank_one FAULTED"),
		vdevData: []byte("NAME HEALTH\nrpool ONLINE\n  disk.1 ONLINE\n  disk_1 REMOVED"),
	}
	c := newTestCollector(t, cli)
	poll := newPoller(t, c)
	initial := poll()
	expected := map[string]string{"tank": "online", "tank.one": "degraded", "tank_one": "faulted"}
	for _, pool := range []string{"tank", "tank.one", "tank_one"} {
		expected[pool+"/disk.1"] = "online"
		expected[pool+"/disk_1"] = "removed"
	}
	assert.Equal(t, expected, activeStates(t, c))

	ids := make(map[string]bool)
	instances := make(map[string]map[string]bool)
	for _, action := range initial.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			pool := a.Labels["pool"]
			path := a.Labels["vdev"]
			if path == "" {
				path = pool
			} else {
				assert.True(t, strings.HasPrefix(path, pool+"/"))
			}
			if instances[path] == nil {
				instances[path] = make(map[string]bool)
			}
			instances[path][a.Meta.Context] = true
			if pool == "tank" {
				ids[a.ChartID] = true
			}
		}
	}
	for path := range expected {
		require.NotEmpty(t, instances[path], path)
		if strings.Contains(path, "/") {
			assert.Equal(t, instances["tank/disk.1"], instances[path])
		} else {
			assert.Equal(t, instances["tank"], instances[path])
		}
	}
	// Removing tank must not remove tank_one.
	original := cli.listData
	cli.listData = []byte("NAME HEALTH\ntank.one ONLINE\ntank_one SUSPENDED")
	removed := make(map[string]bool)
	for _, action := range poll().Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok {
			removed[a.ChartID] = true
		}
	}
	assert.Equal(t, ids, removed)
	cli.listData = original
	created := make(map[string]bool)
	for _, action := range poll().Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			created[a.ChartID] = true
		}
	}
	assert.Equal(t, ids, created)
}

func TestCollector_Cancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cli := fixtureCLI(dataZpoolListWithVdev)
	cli.onVdev = func(string) { cancel() }
	c := newTestCollector(t, cli)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func activeStates(t *testing.T, c *Collector) map[string]string {
	t.Helper()
	got := make(map[string]string)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		if value != 1 {
			return
		}
		if path, ok := labels.Get("vdev"); ok {
			state, _ := labels.Get(metrix.MeasureSetFieldLabel)
			assert.NotContains(t, got, path)
			got[path] = state
		} else if state, ok := labels.Get(name); ok {
			pool, _ := labels.Get("pool")
			assert.NotContains(t, got, pool)
			got[pool] = state
		}
	})
	return got
}

func newTestCollector(t testing.TB, cli zpoolCli) *Collector {
	t.Helper()
	c := New()
	c.BinaryPath = "/bin/sh"
	require.NoError(t, c.Init(t.Context()))
	c.exec = cli
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

// Use one planner across changes to the native template set.
func newPoller(t testing.TB, c *Collector) func() chartengine.Plan {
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

type mockZpoolCLIExec struct {
	listData []byte
	listErr  error
	vdevData []byte
	vdevErr  error
	onVdev   func(string)
}

func fixtureCLI(vdevData []byte) *mockZpoolCLIExec {
	return &mockZpoolCLIExec{
		listData: dataZpoolList,
		vdevData: vdevData,
	}
}

func (m *mockZpoolCLIExec) list(context.Context) ([]byte, error) {
	return m.listData, m.listErr
}

func (m *mockZpoolCLIExec) listWithVdev(_ context.Context, pool string) ([]byte, error) {
	if m.onVdev != nil {
		m.onVdev(pool)
	}
	return []byte(strings.Replace(string(m.vdevData), "rpool", pool, 1)), m.vdevErr
}
