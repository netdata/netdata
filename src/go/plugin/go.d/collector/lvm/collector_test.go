// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_InitAndCleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	require.NotNil(t, c.exec)

	c.exec = &mockLVM{
		data: readFile(t, "testdata/lvs-report.json"),
	}
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		report []byte
		want   map[string]readings
	}{
		"thin pool": {
			report: readFile(t, "testdata/lvs-report.json"),
			want: map[string]readings{
				"cm-vg/root": {"usage_data": new(int64(7889)), "usage_metadata": new(int64(1925))},
			},
		},
		"repeated pool keeps the last available value per field": {
			report: []byte(`{"report":[{"lv":[
				{"vg_name":"vg","lv_name":"pool","lv_attr":"t","data_percent":"5","metadata_percent":"20"},
				{"vg_name":"vg","lv_name":"pool","lv_attr":"t","data_percent":"6","metadata_percent":"-"}
			]}]}`),
			want: map[string]readings{
				"vg/pool": {"usage_data": new(int64(600)), "usage_metadata": new(int64(2000))},
			},
		},
		"distinct names, partial readings and non-pools": {
			report: []byte(`{"report":[{"lv":[
				{"vg_name":"a","lv_name":"pool.1","lv_attr":"t","data_percent":"0","metadata_percent":"-"},
				{"vg_name":"a","lv_name":"pool_1","lv_attr":"t","data_percent":"12.345","metadata_percent":"bad"},
				{"vg_name":"b","lv_name":"pool_1","lv_attr":"t","data_percent":"","metadata_percent":"25"},
				{"vg_name":"a_b","lv_name":"c","lv_attr":"t","data_percent":"NaN","metadata_percent":"100"},
				{"vg_name":"a","lv_name":"b_c","lv_attr":"t","data_percent":"Inf","metadata_percent":"-"},
				{"vg_name":"a","lv_name":"volume","lv_attr":"V","data_percent":"42"},
				{"vg_name":"a","lv_name":"data","lv_attr":"T","data_percent":"42"},
				{"vg_name":"a","lv_attr":"t","data_percent":"42"},
				{"lv_name":"pool","lv_attr":"t","metadata_percent":"42"}
			]},{"lv":[{"vg_name":"b","lv_name":"c","lv_attr":"t","metadata_percent":"0"}]}]}`),
			want: map[string]readings{
				"a/pool.1": {"usage_data": new(int64(0)), "usage_metadata": nil},
				"a/pool_1": {"usage_data": new(int64(1234)), "usage_metadata": nil},
				"b/pool_1": {"usage_data": nil, "usage_metadata": new(int64(2500))},
				"a_b/c":    {"usage_data": nil, "usage_metadata": new(int64(10000))},
				"a/b_c":    {"usage_data": nil, "usage_metadata": nil},
				"b/c":      {"usage_data": nil, "usage_metadata": new(int64(0))},
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &mockLVM{
				data: test.report,
			})
			require.NoError(t, c.Check(t.Context()))
			set := c.ChartTemplateSet()
			plan := newPoller(t, c)()
			assert.Same(t, set, c.ChartTemplateSet())
			assert.Equal(t, test.want, chartReadings(t, plan, make(map[string]chartengine.CreateChartAction)))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_PoolGaps(t *testing.T) {
	fixture := readFile(t, "testdata/lvs-report.json")
	cli := &mockLVM{
		data: fixture,
	}
	c := newTestCollector(t, cli)
	require.NoError(t, c.Check(t.Context()))
	poll := newPoller(t, c)
	charts := make(map[string]chartengine.CreateChartAction)

	// A pool discovered by Check is missing from the first scheduled report.
	cli.data = []byte(`{"report":[{"lv":[{"vg_name":"vg","lv_name":"other","lv_attr":"t","data_percent":"10"}]}]}`)
	for range 10 {
		got := chartReadings(t, poll(), charts)
		require.Equal(t, map[string]readings{
			"cm-vg/root": {"usage_data": nil, "usage_metadata": nil},
			"vg/other":   {"usage_data": new(int64(1000)), "usage_metadata": nil},
		}, got)
	}
	cli.data = fixture
	assert.Equal(t, map[string]readings{
		"cm-vg/root": {"usage_data": new(int64(7889)), "usage_metadata": new(int64(1925))},
		"vg/other":   {"usage_data": nil, "usage_metadata": nil},
	}, chartReadings(t, poll(), charts))
}

func TestCollector_FailedReport(t *testing.T) {
	tests := map[string]mockLVM{
		"command failure": {err: errors.New("lvs failed")},
		"empty response":  {},
		"invalid JSON":    {data: []byte("invalid")},
		"no thin pools":   {data: readFile(t, "testdata/lvs-report-no-thin.json")},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &test)
			require.Error(t, c.Check(t.Context()))

			healthy := &mockLVM{
				data: readFile(t, "testdata/lvs-report.json"),
			}
			c.exec = healthy
			poll := newPoller(t, c)
			charts := make(map[string]chartengine.CreateChartAction)
			before := chartReadings(t, poll(), charts)
			seq := c.MetricStore().Read().CollectMeta().LastSuccessSeq

			c.exec = &test
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Equal(t, seq, meta.LastSuccessSeq)

			c.exec = healthy
			assert.Equal(t, before, chartReadings(t, poll(), charts))
		})
	}
}

func TestCollector_DiscoveryWithoutReadings(t *testing.T) {
	empty := []byte(`{"report":[{"lv":[
		{"vg_name":"vg","lv_name":"inactive","lv_attr":"t","data_percent":"-","metadata_percent":""}
	]}]}`)
	require.Error(t, newTestCollector(t, &mockLVM{
		data: empty,
	}).Check(t.Context()))

	fixture := readFile(t, "testdata/lvs-report.json")
	cli := &mockLVM{
		data: fixture,
	}
	c := newTestCollector(t, cli)
	require.NoError(t, c.Check(t.Context()))
	poll := newPoller(t, c)
	charts := make(map[string]chartengine.CreateChartAction)
	want := chartReadings(t, poll(), charts)

	// A valid inventory still identifies the new pool when the whole poll has no usable values.
	cli.data = empty
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	assert.Equal(t, metrix.CollectStatusFailed, c.MetricStore().Read().CollectMeta().LastAttemptStatus)

	cli.data = fixture
	want["vg/inactive"] = readings{
		"usage_data":     nil,
		"usage_metadata": nil,
	}
	assert.Equal(t, want, chartReadings(t, poll(), charts))
}

func TestCollector_Cancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cli := &mockLVM{
		data:     readFile(t, "testdata/lvs-report.json"),
		onReport: cancel,
	}
	c := newTestCollector(t, cli)
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cli.onReport = func() { t.Fatal("called lvs with a canceled context") }
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
}

type mockLVM struct {
	data     []byte
	err      error
	onReport func()
}

func (m *mockLVM) lvsReportJson() ([]byte, error) {
	if m.onReport != nil {
		m.onReport()
	}
	return m.data, m.err
}

func readFile(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func newTestCollector(t testing.TB, cli *mockLVM) *Collector {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.exec = cli
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

// Poll through one engine so template changes and quiet pools span cycles.
func newPoller(t testing.TB, c *Collector) func() chartengine.Plan {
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

// A nil reading is an explicit gap. An absent key means no update reached the pool.
type readings map[string]*int64

func chartReadings(
	t *testing.T,
	plan chartengine.Plan,
	charts map[string]chartengine.CreateChartAction,
) map[string]readings {
	t.Helper()
	defs, err := collecttest.ChartTemplateCharts(chartTemplateYAML)
	require.NoError(t, err)
	got := make(map[string]readings)
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			require.NotContains(t, charts, a.ChartID)
			charts[a.ChartID] = a
		case chartengine.RemoveChartAction:
			t.Fatalf("unexpected removal of %s", a.ChartID)
		case chartengine.UpdateChartAction:
			ch := charts[a.ChartID]
			require.Equal(t, "thin_pool", ch.Labels["volume_type"])
			key := ch.Labels["vg_name"] + "/" + ch.Labels["lv_name"]
			if got[key] == nil {
				got[key] = make(readings)
			}
			for _, value := range a.Values {
				var reading *int64
				if !value.IsEmpty {
					reading = new(value.Int64)
				}
				for _, dim := range defs[ch.Meta.Context].Dimensions {
					if dim.Name == value.Name {
						got[key][dim.Selector] = reading
					}
				}
			}
		}
	}
	return got
}
