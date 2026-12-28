// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package lvm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		lvs     mockLVS
		wantErr string
	}{
		"active pool": {
			lvs: mockLVS{
				output: lvsOutput(poolRow("vg", "pool", "42.00", "10.00")),
			},
		},
		"active and inactive pools": {
			lvs: mockLVS{
				output: lvsOutput(inactivePoolRow("vg", "inactive"), poolRow("vg", "pool", "42.00", "10.00")),
			},
		},
		"failed pool": {
			lvs: mockLVS{
				output: lvsOutput(failedPoolRow("vg", "pool")),
			},
		},
		"only inactive pools": {
			lvs: mockLVS{
				output: lvsOutput(inactivePoolRow("vg", "inactive")),
			},
			wantErr: "thin pools have no usage readings",
		},
		// lvs prints this in a container without access to device-mapper and to one of the disks.
		"only an inactive pool with a missing disk": {
			lvs: mockLVS{
				output: lvsOutput(strings.Replace(inactivePoolRow("vg", "pool"), "twi---tz--", "twi---tzp-", 1)),
			},
			wantErr: "thin pools have no usage readings",
		},
		"no thin pools": {
			lvs: mockLVS{
				output: lvsOutput(),
			},
			wantErr: "no thin pools found",
		},
		"lvs fails": {
			lvs: mockLVS{
				err: errors.New("exit status 5"),
			},
			wantErr: "lvs report: exit status 5",
		},
		"lvs prints no report": {
			lvs: mockLVS{
				output: "",
			},
			wantErr: "parse lvs report: unexpected end of JSON input",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &test.lvs)
			err := c.Check(t.Context())
			if test.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, test.wantErr)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		output string
		want   map[string]poolReadings
	}{
		"used space in hundredths of a percent": {
			output: lvsOutput(poolRow("vg", "pool", "0.29", "100.00"), poolRow("vg", "empty", "0.00", "10.84")),
			want: map[string]poolReadings{
				"vg/pool":  {state: "healthy", data: new(int64(29)), metadata: new(int64(10000))},
				"vg/empty": {state: "healthy", data: new(int64(0)), metadata: new(int64(1084))},
			},
		},
		"missing readings are gaps": {
			output: lvsOutput(poolRow("vg", "pool", "42.00", ""), inactivePoolRow("vg", "inactive")),
			want: map[string]poolReadings{
				"vg/pool":     {state: "healthy", data: new(int64(4200))},
				"vg/inactive": {state: "inactive"},
			},
		},
		"failed pool": {
			output: lvsOutput(failedPoolRow("vg", "pool")),
			want:   map[string]poolReadings{"vg/pool": {state: "failed"}},
		},
		"only an inactive pool": {
			output: lvsOutput(inactivePoolRow("vg", "inactive")),
			want:   map[string]poolReadings{"vg/inactive": {state: "inactive"}},
		},
		// Chart IDs made from the labels would be the same for some of these pools.
		"names that are easy to mix up": {
			output: lvsOutput(
				poolRow("vg", "pool.1", "1.00", "10.00"),
				poolRow("vg", "pool_1", "2.00", "20.00"),
				poolRow("vg", "pool+1", "3.00", "30.00"),
				poolRow("a", "b_c", "4.00", "40.00"),
				poolRow("a_b", "c", "5.00", "50.00"),
				poolRow("a", "bc", "6.00", "60.00"),
				poolRow("ab", "c", "7.00", "70.00"),
			),
			want: map[string]poolReadings{
				"vg/pool.1": {state: "healthy", data: new(int64(100)), metadata: new(int64(1000))},
				"vg/pool_1": {state: "healthy", data: new(int64(200)), metadata: new(int64(2000))},
				"vg/pool+1": {state: "healthy", data: new(int64(300)), metadata: new(int64(3000))},
				"a/b_c":     {state: "healthy", data: new(int64(400)), metadata: new(int64(4000))},
				"a_b/c":     {state: "healthy", data: new(int64(500)), metadata: new(int64(5000))},
				"a/bc":      {state: "healthy", data: new(int64(600)), metadata: new(int64(6000))},
				"ab/c":      {state: "healthy", data: new(int64(700)), metadata: new(int64(7000))},
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &mockLVS{
				output: test.output,
			})
			assert.Equal(t, test.want, newPoller(t, c)())
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

// Dashboards and stored history refer to charts by ID.
func TestCollector_ChartIDs(t *testing.T) {
	c := newTestCollector(t, &mockLVS{
		output: lvsOutput(poolRow("vg-0", "pool.1", "42.00", "10.00")),
	})
	newPoller(t, c)()

	var ids []string
	for _, entry := range c.ChartTemplateSet().Entries() {
		for _, group := range entry.Groups {
			for _, chart := range group.Charts {
				ids = append(ids, chart.ID)
			}
		}
	}
	assert.Equal(t, []string{
		"lvm_lv_health_state_vg-0/pool.1",
		"lvm_lv_data_space_utilization_vg-0/pool.1",
		"lvm_lv_metadata_space_utilization_vg-0/pool.1",
	}, ids)
}

func TestCollector_RemovedPool(t *testing.T) {
	first, second := poolRow("vg", "first", "1.00", "10.00"), poolRow("vg", "second", "2.00", "20.00")
	firstReadings := poolReadings{
		state:    "healthy",
		data:     new(int64(100)),
		metadata: new(int64(1000)),
	}
	secondReadings := poolReadings{
		state:    "healthy",
		data:     new(int64(200)),
		metadata: new(int64(2000)),
	}
	lvs := &mockLVS{}
	c := newTestCollector(t, lvs)
	poll := newPoller(t, c)

	steps := []struct {
		name string
		rows []string
		want map[string]poolReadings
	}{
		{
			name: "two pools",
			rows: []string{first, second},
			want: map[string]poolReadings{"vg/first": firstReadings, "vg/second": secondReadings},
		},
		{
			name: "one pool removed",
			rows: []string{second},
			want: map[string]poolReadings{"vg/second": secondReadings},
		},
		{
			name: "one pool replaced by another",
			rows: []string{first},
			want: map[string]poolReadings{"vg/first": firstReadings},
		},
		{
			name: "last pool removed",
			want: map[string]poolReadings{},
		},
		{
			name: "pool created again",
			rows: []string{first},
			want: map[string]poolReadings{"vg/first": firstReadings},
		},
	}
	for _, step := range steps {
		lvs.output = lvsOutput(step.rows...)
		assert.Equal(t, step.want, poll(), step.name)
	}
}

// lvs leaves out a volume group whose disks it cannot read, without an error.
func TestCollector_UnreadablePools(t *testing.T) {
	var log bytes.Buffer
	report := lvsOutput(
		poolRow("vg-0", "pool-1", "42.00", "10.00"),
		poolRow("vg", "data", "1.00", "2.00"),
		poolRow("vg", "removed", "3.00", "4.00"),
		failedPoolRow("vg", "failed"),
	)
	lvs := &mockLVS{
		output: report,
	}
	c := newTestCollector(t, lvs)
	c.Logger = logger.NewWithWriter(&log)
	addDeviceMapperDevice(t, c.sysBlockDir, "dm-3", "vg--0-pool--1_tdata")
	addDeviceMapperDevice(t, c.sysBlockDir, "dm-4", "vg-data_tdata")
	addDeviceMapperDevice(t, c.sysBlockDir, "dm-5", "vg-failed_tdata")
	poll := newPoller(t, c)
	want := poll()

	// The pools that are still active keep their charts, with gaps, for longer than the default chart expiry.
	lvs.output = lvsOutput()
	for range 10 {
		require.Equal(t, map[string]poolReadings{
			"vg-0/pool-1": {state: "unreadable"},
			"vg/data":     {state: "unreadable"},
			"vg/failed":   {state: "failed"},
		}, poll())
	}
	assert.Equal(t, 1, strings.Count(log.String(), "lvs does not report active thin pools"))
	assert.Contains(t, log.String(), "readable: vg-0/pool-1, vg/data, vg/failed")

	lvs.output = report
	assert.Equal(t, want, poll())

	lvs.output = lvsOutput()
	require.NoError(t, os.RemoveAll(filepath.Join(c.sysBlockDir, "dm-3")))
	assert.Equal(t, map[string]poolReadings{
		"vg/data":   {state: "unreadable"},
		"vg/failed": {state: "failed"},
	}, poll())
}

func TestCollector_UnknownDevices(t *testing.T) {
	report := lvsOutput(poolRow("vg", "pool", "42.00", "10.00"))
	lvs := &mockLVS{
		output: report,
	}
	c := newTestCollector(t, lvs)
	poll := newPoller(t, c)
	want := poll()
	templates := c.ChartTemplateSet()

	// Without the list of devices, a missing pool can be active or removed.
	lvs.output = lvsOutput()
	require.NoError(t, os.RemoveAll(c.sysBlockDir))
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Same(t, templates, c.ChartTemplateSet())

	lvs.output = report
	assert.Equal(t, want, poll())
}

func TestCollector_StableTemplates(t *testing.T) {
	lvs := &mockLVS{
		output: lvsOutput(poolRow("vg", "first", "1.00", "10.00"), poolRow("vg", "second", "2.00", "20.00")),
	}
	c := newTestCollector(t, lvs)
	poll := newPoller(t, c)
	poll()
	templates := c.ChartTemplateSet()

	lvs.output = lvsOutput(inactivePoolRow("vg", "second"), poolRow("vg", "first", "3.00", "30.00"))
	poll()
	assert.Same(t, templates, c.ChartTemplateSet())
}

func TestCollector_FailedPoll(t *testing.T) {
	tests := map[string]mockLVS{
		"lvs fails":            {err: errors.New("exit status 5")},
		"lvs prints no report": {output: ""},
	}
	for name, failed := range tests {
		t.Run(name, func(t *testing.T) {
			healthy := &mockLVS{
				output: lvsOutput(poolRow("vg", "pool", "42.00", "10.00")),
			}
			c := newTestCollector(t, healthy)
			poll := newPoller(t, c)
			want := poll()
			before := c.MetricStore().Read().CollectMeta()

			c.lvs = &failed
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			after := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
			assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)

			c.lvs = healthy
			assert.Equal(t, want, poll())
		})
	}
}

func TestCollector_Cancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lvs := &mockLVS{
		output:   lvsOutput(poolRow("vg", "pool", "42.00", "10.00")),
		onReport: cancel,
	}
	c := newTestCollector(t, lvs)
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	assert.Equal(t, 1, lvs.calls)

	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Equal(t, 1, lvs.calls)
}

func newTestCollector(t *testing.T, lvs *mockLVS) *Collector {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.lvs = lvs
	c.sysBlockDir = t.TempDir()
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

func addDeviceMapperDevice(t *testing.T, sysBlockDir, device, name string) {
	t.Helper()
	dir := filepath.Join(sysBlockDir, device, "dm")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "name"), []byte(name+"\n"), 0o644))
}

type mockLVS struct {
	output   string
	err      error
	onReport func()
	calls    int
}

func (m *mockLVS) report() ([]byte, error) {
	m.calls++
	if m.onReport != nil {
		m.onReport()
	}
	return []byte(m.output), m.err
}

// lvsOutput returns an lvs report with an ordinary volume, a thin volume and the given rows.
func lvsOutput(rows ...string) string {
	rows = append([]string{
		`{"vg_name":"vg", "lv_name":"root", "lv_attr":"-wi-ao----", "data_percent":"", "metadata_percent":""}`,
		`{"vg_name":"vg", "lv_name":"thin", "lv_attr":"Vwi-aotz--", "data_percent":"33.33", "metadata_percent":""}`,
	}, rows...)
	return `{"report": [{"lv": [` + strings.Join(rows, ",") + `]}], "log": []}`
}

// poolRow returns the row of a thin pool in an lvs report.
func poolRow(vg, lv, data, metadata string) string {
	return fmt.Sprintf(
		`{"vg_name":%q, "lv_name":%q, "lv_attr":"twi-aotz--", "data_percent":%q, "metadata_percent":%q}`,
		vg, lv, data, metadata,
	)
}

// inactivePoolRow returns the row of a thin pool that is not active.
func inactivePoolRow(vg, lv string) string {
	return fmt.Sprintf(
		`{"vg_name":%q, "lv_name":%q, "lv_attr":"twi---tz--", "data_percent":"", "metadata_percent":""}`,
		vg, lv,
	)
}

// failedPoolRow returns the row of a thin pool in fail mode.
func failedPoolRow(vg, lv string) string {
	return fmt.Sprintf(
		`{"vg_name":%q, "lv_name":%q, "lv_attr":"twi-aotzF-", "data_percent":"", "metadata_percent":""}`,
		vg, lv,
	)
}

// poolReadings holds the values that one poll sends to the charts of a pool. A nil value is a gap.
type poolReadings struct {
	state          string
	data, metadata *int64
}

// newPoller returns a function that runs one successful cycle and returns the readings of every pool that has charts,
// by <vg_name>/<lv_name>. It keeps one planner across cycles and fails if a chart that exists is created again.
func newPoller(t *testing.T, c *Collector) func() map[string]poolReadings {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	source, err := collectorapi.NewChartTemplateSource(c)
	require.NoError(t, err)
	_, err = source.Capture()
	require.NoError(t, err)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	charts := make(map[string]chartengine.CreateChartAction)

	return func() map[string]poolReadings {
		t.Helper()
		cycle.BeginCycle()
		require.NoError(t, c.Collect(t.Context()))
		templates, err := source.Capture()
		require.NoError(t, err)
		require.NoError(t, cycle.CommitCycleSuccess())
		reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
		attempt, err := engine.PreparePlanWithOptions(reader, chartengine.PlanOptions{
			TemplateSet: templates,
		})
		require.NoError(t, err)
		plan := attempt.Plan()
		require.NoError(t, attempt.Commit())

		pools := make(map[string]poolReadings)
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				require.NotContains(t, charts, a.ChartID)
				charts[a.ChartID] = a
			case chartengine.RemoveChartAction:
				require.Contains(t, charts, a.ChartID)
				delete(charts, a.ChartID)
			case chartengine.UpdateChartAction:
				chart := charts[a.ChartID]
				require.Equal(t, "thin_pool", chart.Labels["volume_type"])
				name := poolName(chart)
				pool := pools[name]
				if chart.Meta.Context == "lvm.lv_health_state" {
					pool.state = activeState(t, a)
					pools[name] = pool
					continue
				}
				require.Len(t, a.Values, 1)
				var value *int64
				if !a.Values[0].IsEmpty {
					value = new(a.Values[0].Int64)
				}
				switch chart.Meta.Context {
				case "lvm.lv_data_space_utilization":
					pool.data = value
				case "lvm.lv_metadata_space_utilization":
					pool.metadata = value
				default:
					t.Fatalf("unexpected context %s", chart.Meta.Context)
				}
				pools[name] = pool
			}
		}
		for _, chart := range charts {
			require.Contains(t, pools, poolName(chart), "chart without an update")
		}
		return pools
	}
}

// activeState returns the only state of a health chart that is set.
func activeState(t *testing.T, action chartengine.UpdateChartAction) string {
	t.Helper()
	var active []string
	for _, value := range action.Values {
		if value.Int64 == 1 {
			active = append(active, value.Name)
		}
	}
	require.Len(t, active, 1)
	return active[0]
}

func poolName(chart chartengine.CreateChartAction) string {
	return chart.Labels["vg_name"] + "/" + chart.Labels["lv_name"]
}
