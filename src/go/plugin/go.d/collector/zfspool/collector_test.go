// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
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
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		binaryPath string
		wantErr    bool
	}{
		"absolute path":    {binaryPath: "/bin/sh"},
		"name in PATH":     {binaryPath: "sh"},
		"no binary path":   {binaryPath: "", wantErr: true},
		"name not in PATH": {binaryPath: "zpool!!!", wantErr: true},
		"missing binary":   {binaryPath: "/bin/zpool!!!", wantErr: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.BinaryPath = test.binaryPath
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

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		zpool   *mockZpool
		wantErr bool
	}{
		"pools": {
			zpool: newMockZpool(testPool{"tank", "ONLINE", "sda  ONLINE"}, testPool{"data", "FAULTED", "sdb  UNAVAIL"}),
		},
		"no pools": {
			zpool:   newMockZpool(),
			wantErr: true,
		},
		"pool list fails": {
			zpool: &mockZpool{
				poolsErr: errors.New("mock error"),
			},
			wantErr: true,
		},
		"pool list is not a table": {
			zpool: &mockZpool{
				pools: "unexpected message",
			},
			wantErr: true,
		},
		"vdev list of a pool fails": {
			zpool: &mockZpool{
				pools: "NAME  HEALTH\ntank  ONLINE\n",
			},
			wantErr: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.zpool)
			err := c.Check(t.Context())
			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	pools, err := os.ReadFile("testdata/zpool-list.txt")
	require.NoError(t, err)
	tankVdevs, err := os.ReadFile("testdata/zpool-list-vdev.txt")
	require.NoError(t, err)
	zpool := newMockZpool(testPool{"my pool", "ONLINE", "sda  ONLINE"}, testPool{"zion", "FAULTED", "sdb  REMOVED"})
	zpool.pools = string(pools)
	zpool.vdevs["tank"] = string(tankVdevs)
	c := newTestCollector(t, zpool)

	poll := newPoller(t, c)
	poll()

	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assert.Equal(t, map[string]string{
		"my pool":                       "online",
		"my pool/sda":                   "online",
		"tank":                          "degraded",
		"tank/mirror-0":                 "degraded",
		"tank/mirror-0/loop101":         "online",
		"tank/mirror-0/spare-1":         "degraded",
		"tank/mirror-0/spare-1/loop102": "offline",
		"tank/mirror-0/spare-1/loop109": "online",
		"tank/dedup/loop105":            "online",
		"tank/special/mirror-1":         "online",
		"tank/special/mirror-1/loop103": "online",
		"tank/special/mirror-1/loop104": "online",
		"tank/logs/mirror-3":            "online",
		"tank/logs/mirror-3/loop106":    "online",
		"tank/logs/mirror-3/loop107":    "online",
		"tank/cache/loop108":            "unavail",
		"tank/spare/loop109":            "", // a spare in use: no known state is active
		"zion":                          "faulted",
		"zion/sdb":                      "removed",
	}, healthByName(t, c))

	readings := make(map[string]float64)
	c.MetricStore().Read().ForEachSeries(func(name string, labels metrix.LabelView, v float64) {
		pool, _ := labels.Get("pool")
		_, metric, _ := strings.Cut(name, ".")
		readings[pool+" "+metric] = v
	})
	assert.Equal(t, map[string]float64{
		"my pool pool_used_bytes":    152064,
		"my pool pool_free_bytes":    117288448,
		"my pool pool_utilization":   0,
		"my pool pool_fragmentation": 4,
		"tank pool_used_bytes":       202752,
		"tank pool_free_bytes":       352118784,
		"tank pool_utilization":      0,
		"tank pool_fragmentation":    0,
	}, readings)
}

func TestCollector_FailedPoolList(t *testing.T) {
	tests := map[string]*mockZpool{
		"command failure": {poolsErr: errors.New("mock error")},
		"not a table":     {pools: "unexpected message"},
	}
	for name, failed := range tests {
		t.Run(name, func(t *testing.T) {
			healthy := newMockZpool(testPool{"tank", "ONLINE", "sda  ONLINE"})
			c := newTestCollector(t, healthy)
			poll := newPoller(t, c)
			initial := poll()
			before := c.MetricStore().Read().CollectMeta()

			c.zpool = failed
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			after := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
			assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)

			c.zpool = healthy
			assert.ElementsMatch(t, chartUpdates(initial), poll().Actions)
		})
	}
}

func TestCollector_FailedVdevList(t *testing.T) {
	tests := map[string]string{
		"command failure": "", // the mock has no list for the pool
		"not a table":     "unexpected message",
		"pool only":       "NAME  HEALTH\ntank  ONLINE\n",
	}
	for name, output := range tests {
		t.Run(name, func(t *testing.T) {
			zpool := newMockZpool(testPool{"tank", "ONLINE", "sda  ONLINE"}, testPool{"data", "ONLINE", "sdb  ONLINE"})
			c := newTestCollector(t, zpool)
			poll := newPoller(t, c)
			initial := poll()
			healthyVdevs := zpool.vdevs["tank"]

			// The vdevs of the pool get no values, which the Agent shows as gaps, and their charts stay for longer
			// than the default chart expiry. The other pool is not affected.
			if output == "" {
				delete(zpool.vdevs, "tank")
			} else {
				zpool.vdevs["tank"] = output
			}
			for range 10 {
				assert.Len(t, poll().Actions, len(chartUpdates(initial))-1)
				assert.Equal(t, map[string]string{
					"tank":     "online",
					"data":     "online",
					"data/sdb": "online",
				}, healthByName(t, c))
			}

			zpool.vdevs["tank"] = healthyVdevs
			assert.ElementsMatch(t, chartUpdates(initial), poll().Actions)
		})
	}
}

func TestCollector_UnavailablePool(t *testing.T) {
	zpool := newMockZpool(testPool{"tank", "ONLINE", "sda  ONLINE"})
	c := newTestCollector(t, zpool)
	poll := newPoller(t, c)
	const header = "NAME  ALLOC  FREE  CAP  FRAG  HEALTH\n"
	zpool.pools = header + "tank  30  70  30  5  ONLINE\n"
	initial := poll()
	require.NotEmpty(t, chartUpdates(initial))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	// ZFS has only the health of a pool that it cannot open. The other charts of the pool stay without values.
	zpool.pools = header + "tank  -  -  -  -  FAULTED\n"
	for range 10 {
		plan := poll()
		assert.Len(t, plan.Actions, 2)
		assert.Len(t, chartUpdates(plan), 2)
		assert.Equal(t, map[string]string{"tank": "faulted", "tank/sda": "online"}, healthByName(t, c))
	}

	zpool.pools = header + "tank  30  70  30  5  ONLINE\n"
	assert.ElementsMatch(t, chartUpdates(initial), poll().Actions)
}

func TestCollector_PoolLifecycle(t *testing.T) {
	tank := testPool{"tank", "ONLINE", "sda  ONLINE"}
	backup := testPool{"tank_backup", "ONLINE", "sdb  ONLINE"}
	c := newTestCollector(t, newMockZpool(tank, backup))
	poll := newPoller(t, c)
	first := poll()
	charts := createdCharts(first)
	templates := c.ChartTemplateSet()
	poll()
	assert.Same(t, templates, c.ChartTemplateSet())

	c.zpool = newMockZpool(testPool{"tank", "ONLINE", "sdc  ONLINE"}, backup)
	replaced := poll()
	assert.ElementsMatch(t, charts["tank/sda"], removedCharts(replaced))
	maps.Copy(charts, createdCharts(replaced))
	require.NotEmpty(t, charts["tank/sdc"])

	// Exporting "tank" must leave "tank_backup" alone despite the shared prefix.
	c.zpool = newMockZpool(backup)
	assert.ElementsMatch(t, slices.Concat(charts["tank"], charts["tank/sdc"]), removedCharts(poll()))

	c.zpool = newMockZpool()
	empty := poll()
	assert.ElementsMatch(t, slices.Concat(charts["tank_backup"], charts["tank_backup/sdb"]), removedCharts(empty))
	assert.Empty(t, chartUpdates(empty))
	assert.Empty(t, poll().Actions)

	c.zpool = newMockZpool(tank, backup)
	assert.ElementsMatch(t, first.Actions, poll().Actions)
}

func TestCollector_SpecialNames(t *testing.T) {
	c := newTestCollector(t, newMockZpool(
		testPool{"tank.one", "ONLINE", "disk.1  ONLINE\n  disk_1  OFFLINE"},
		testPool{"tank_one", "DEGRADED", "disk.1  FAULTED\n  disk_1  REMOVED"},
		testPool{"my pool", "ONLINE", "sda  ONLINE"},
	))
	charts := createdCharts(newPoller(t, c)())

	assert.Equal(t, map[string]string{
		"tank.one":        "online",
		"tank.one/disk.1": "online",
		"tank.one/disk_1": "offline",
		"tank_one":        "degraded",
		"tank_one/disk.1": "faulted",
		"tank_one/disk_1": "removed",
		"my pool":         "online",
		"my pool/sda":     "online",
	}, healthByName(t, c))
	assert.Equal(t, map[string][]string{
		"tank.one":        {"zfspool_tank.one_health_state"},
		"tank.one/disk.1": {"vdev_tank.one/disk.1_health_state"},
		"tank.one/disk_1": {"vdev_tank.one/disk_1_health_state"},
		"tank_one":        {"zfspool_tank_one_health_state"},
		"tank_one/disk.1": {"vdev_tank_one/disk.1_health_state"},
		"tank_one/disk_1": {"vdev_tank_one/disk_1_health_state"},
		"my pool":         {"zfspool_my%20pool_health_state"},
		"my pool/sda":     {"vdev_my%20pool/sda_health_state"},
	}, charts)
}

func TestCollector_Cancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	zpool := newMockZpool(testPool{"tank", "ONLINE", "sda  ONLINE"})
	zpool.onListVdevs = cancel
	c := newTestCollector(t, zpool)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
}

func newTestCollector(t *testing.T, zpool zpoolCLI) *Collector {
	t.Helper()
	c := New()
	c.BinaryPath = "/bin/sh"
	require.NoError(t, c.Init(t.Context()))
	c.zpool = zpool
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

// newPoller returns a function that runs one successful collection cycle and returns its committed chart plan. The
// planner is the same for all polls, so the plans follow the charts across changes of the native template set.
func newPoller(t *testing.T, c *Collector) func() chartengine.Plan {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	source, err := collectorapi.NewChartTemplateSource(c)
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

// healthByName returns the active state of each pool and vdev, by pool name and vdev path. The state is empty when no
// state is active.
func healthByName(t *testing.T, c *Collector) map[string]string {
	t.Helper()
	got := make(map[string]string)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, v float64) {
		state, ok := labels.Get(name) // a state label has the name of its state set
		if !ok {
			return
		}
		owner := labelsOwner(labels.CloneMap())
		if v == 0 {
			state = ""
		}
		if got[owner] != "" && state != "" {
			t.Errorf("%s has two active states: %s and %s", owner, got[owner], state)
		}
		got[owner] += state
	})
	return got
}

func labelsOwner(labels map[string]string) string {
	if path := labels["vdev"]; path != "" {
		return path
	}
	return labels["pool"]
}

// createdCharts returns the IDs of the charts that the plan creates, by pool name and vdev path.
func createdCharts(plan chartengine.Plan) map[string][]string {
	charts := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			owner := labelsOwner(a.Labels)
			charts[owner] = append(charts[owner], a.ChartID)
		}
	}
	return charts
}

func removedCharts(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok {
			ids = append(ids, a.ChartID)
		}
	}
	return ids
}

// chartUpdates returns the actions of the plan that send values.
func chartUpdates(plan chartengine.Plan) []chartengine.EngineAction {
	var updates []chartengine.EngineAction
	for _, action := range plan.Actions {
		if _, ok := action.(chartengine.UpdateChartAction); ok {
			updates = append(updates, action)
		}
	}
	return updates
}

type testPool struct {
	name, health string
	vdevs        string // rows of the vdev table
}

// mockZpool prints the tables of zpool list.
type mockZpool struct {
	pools       string
	poolsErr    error
	vdevs       map[string]string // by pool
	onListVdevs func()
}

func newMockZpool(pools ...testPool) *mockZpool {
	m := &mockZpool{
		pools: "no pools available\n",
		vdevs: make(map[string]string),
	}
	if len(pools) > 0 {
		m.pools = "NAME  HEALTH\n"
	}
	for _, pool := range pools {
		row := pool.name + "  " + pool.health + "\n"
		m.pools += row
		m.vdevs[pool.name] = "NAME  HEALTH\n" + row + "  " + pool.vdevs + "\n"
	}
	return m
}

func (m *mockZpool) listPools(context.Context) ([]byte, error) {
	return []byte(m.pools), m.poolsErr
}

func (m *mockZpool) listVdevs(ctx context.Context, pool string) ([]byte, error) {
	if m.onListVdevs != nil {
		m.onListVdevs()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	vdevs, ok := m.vdevs[pool]
	if !ok {
		return nil, fmt.Errorf("cannot open '%s': no such pool", pool)
	}
	return []byte(vdevs), nil
}
