// SPDX-License-Identifier: GPL-3.0-or-later

package nvme

import (
	"fmt"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/nvme.conf")
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	collecttest.AssertHealthAlertsMatchMetadataWith(
		t,
		health,
		metadata,
		collecttest.HealthAlertsCheck{
			ChartTemplate: template,
		},
	)

	charts, err := collecttest.ChartTemplateCharts(template)
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	// Preserve the published metadata and the v1 presentation independently.
	// The v1 chart for temp2 time also carried the temp1 title.
	for i, metric := range module.Metrics {
		switch metric.Name {
		case "nvme.device_estimated_endurance_perc", "nvme.device_available_spare_perc":
			if metric.Unit == "%" {
				module.Metrics[i].Unit = "percentage"
			}
		case "nvme.device_thermal_mgmt_temp2_time":
			if metric.Description == "Thermal management temp2 time" {
				module.Metrics[i].Description = "Thermal management temp1 time"
			}
		}
	}
	require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil))
}

// The golden records the v1 collector's chart definitions and values for the v2.11 fixture.
func TestCollector_V1ChartParity(t *testing.T) {
	c, _ := fixtureCollector(t, "v2.11", "nvme-smart-log.json")
	plan := collectPlan(t, c, newEngine(t, c))
	charts := make(map[string]chartengine.CreateChartAction)
	dims := make(map[[2]string]chartengine.CreateDimensionAction)
	rows := make(map[string]map[string][]string)
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			charts[a.ChartID] = a
			assert.Equal(t, map[string]string{
				"device":       a.Labels["device"],
				"model_number": "Seagate FireCuda 530 ZP4000GM30023",
			}, a.Labels)
		case chartengine.CreateDimensionAction:
			dims[[2]string{a.ChartID, a.Name}] = a
		case chartengine.UpdateChartAction:
			chart := charts[a.ChartID]
			meta := chart.Meta
			dev := chart.Labels["device"]
			if rows[dev] == nil {
				rows[dev] = make(map[string][]string)
			}
			for _, v := range a.Values {
				require.False(t, v.IsEmpty, "%s/%s/%s", dev, meta.Context, v.Name)
				d := dims[[2]string{a.ChartID, v.Name}]
				row := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%d\t%d\t%t\t%t\t%d",
					meta.Context, meta.Family, meta.Title, meta.Type, meta.Units, meta.Priority, v.Name,
					d.Algorithm, d.Multiplier, d.Divisor, d.Hidden, d.Float, v.Int64)
				rows[dev][meta.Context] = append(rows[dev][meta.Context], row)
			}
		}
	}
	_, records, _ := strings.Cut(strings.TrimSpace(string(readFile(t, "testdata/v1-charts.tsv"))), "\n")
	want := make(map[string][]string)
	for line := range strings.SplitSeq(records, "\n") {
		ctx, _, _ := strings.Cut(line, "\t")
		want[ctx] = append(want[ctx], line)
	}
	assert.Equal(t, map[string]map[string][]string{"nvme0": want, "nvme1": want, "nvme2": want}, rows)
}

func TestCollector_CriticalWarnings(t *testing.T) {
	for name, test := range map[string]struct {
		warning string
		active  []string
	}{
		"available spare":   {warning: "1", active: []string{"available_spare"}},
		"temperature":       {warning: "2", active: []string{"temp_threshold"}},
		"reliability":       {warning: "4", active: []string{"nvm_subsystem_reliability"}},
		"read only":         {warning: "8", active: []string{"read_only"}},
		"backup":            {warning: "16", active: []string{"volatile_mem_backup_failed"}},
		"persistent memory": {warning: "32", active: []string{"persistent_memory_read_only"}},
		"quoted":            {warning: `"18"`, active: []string{"temp_threshold", "volatile_mem_backup_failed"}},
		"nested":            {warning: `{"value":36}`, active: []string{"nvm_subsystem_reliability", "persistent_memory_read_only"}},
	} {
		t.Run(name, func(t *testing.T) {
			c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
			cli.inventory = []byte(`{"Devices":[{"DevicePath":"/dev/nvme0n1"}]}`)
			cli.log = []byte(`{"critical_warning":` + test.warning + `}`)
			plan := collectPlan(t, c, newEngine(t, c))
			var active []string
			for _, value := range firstChartValues(t, plan, "nvme.device_critical_warnings_state") {
				require.False(t, value.IsEmpty, value.Name)
				if value.Int64 != 0 {
					assert.Equal(t, int64(1), value.Int64)
					active = append(active, value.Name)
				}
			}
			assert.ElementsMatch(t, test.active, active)
		})
	}
}

func TestCollector_MissingFields(t *testing.T) {
	c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
	cli.inventory = []byte(`{"Devices":[{"DevicePath":"/dev/nvme0n1"}]}`)
	cli.log = []byte(`{"avail_spare":0,"temperature":"unavailable","critical_warning":null}`)
	plan := collectPlan(t, c, newEngine(t, c))
	spare := firstChartValues(t, plan, "nvme.device_available_spare_perc")
	require.Len(t, spare, 1)
	assert.False(t, spare[0].IsEmpty)
	assert.Zero(t, spare[0].Int64)
	for _, ctx := range []string{"nvme.device_composite_temperature", "nvme.device_critical_warnings_state", "nvme.device_media_errors_rate"} {
		for _, value := range firstChartValues(t, plan, ctx) {
			assert.True(t, value.IsEmpty, "%s/%s", ctx, value.Name)
		}
	}
}

func firstChartValues(t *testing.T, plan chartengine.Plan, context string) []chartengine.UpdateDimensionValue {
	t.Helper()
	var id string
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			if a.Meta.Context == context {
				id = a.ChartID
			}
		case chartengine.UpdateChartAction:
			if a.ChartID == id {
				require.NotEmpty(t, a.Values)
				return a.Values
			}
		}
	}
	t.Fatalf("no chart update for %s", context)
	return nil
}

func newEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t.Context(), c))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

// Keep one planner across discovery, failed SMART reads, recovery and inventory changes.
func TestCollector_ChartLifecycle(t *testing.T) {
	c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
	cli.inventory = []byte(`{"Devices":[
        {"DevicePath":"/dev/nvme1n1","ModelNumber":"first"},
        {"DevicePath":"/dev/nvme1n2","ModelNumber":"duplicate"},
        {"DevicePath":"/dev/nvme10n1","ModelNumber":"second"},
        {"DevicePath":"/dev/sda"}
    ]}`)
	require.NoError(t, c.Check(t.Context()))
	assert.ElementsMatch(t, []string{"/dev/nvme1", "/dev/nvme10"}, cli.reads)
	cli.reads = nil
	engine := newEngine(t, c)

	// One controller becomes unreadable between detection and the first scheduled poll.
	cli.failed = map[string]bool{"/dev/nvme1": true}
	first := collectPlan(t, c, engine)
	assert.Equal(t, 1, cli.lists)
	assert.ElementsMatch(t, []string{"/dev/nvme1", "/dev/nvme10"}, cli.reads)
	devices := map[string]string{}
	var one, ten []string
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			device := a.Labels["device"]
			devices[a.ChartID] = device
			switch device {
			case "nvme1":
				assert.Equal(t, "first", a.Labels["model_number"])
				one = append(one, a.ChartID)
			case "nvme10":
				assert.Equal(t, "second", a.Labels["model_number"])
				ten = append(ten, a.ChartID)
			default:
				t.Fatalf("unexpected device %q", device)
			}
		}
	}
	require.Len(t, one, 16)
	require.Len(t, ten, 16)

	checkUpdates := func(plan chartengine.Plan, missing string) {
		t.Helper()
		counts := map[string]int{}
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.UpdateChartAction:
				device := devices[a.ChartID]
				for _, v := range a.Values {
					assert.Equal(t, device == missing, v.IsEmpty, "%s/%s", a.ChartID, v.Name)
					counts[device]++
				}
			case chartengine.RemoveChartAction, chartengine.UpdateChartLabelsAction:
				t.Fatalf("unexpected chart change: %v", a)
			}
		}
		assert.Equal(t, map[string]int{"nvme1": 22, "nvme10": 22}, counts)
	}
	checkUpdates(first, "nvme1")
	// Longer than both chart expiry and the store's default series retention.
	for range 12 {
		checkUpdates(collectPlan(t, c, engine), "nvme1")
	}
	cli.failed = nil
	checkUpdates(collectPlan(t, c, engine), "")
	assert.Equal(t, 14, cli.lists)

	// A failed read forces a new list. Retire only nvme1, even if the remaining
	// controller is unreadable, then retire it on a successful empty inventory.
	cli.failed = map[string]bool{"/dev/nvme1": true}
	checkUpdates(collectPlan(t, c, engine), "nvme1")
	cli.inventory = []byte(`{"Devices":[{"DevicePath":"/dev/nvme10n1","ModelNumber":"second"}]}`)
	cli.failed = map[string]bool{"/dev/nvme10": true}
	assert.ElementsMatch(t, one, removedCharts(collectPlan(t, c, engine)))
	cli.inventory = readFile(t, "testdata/nvme-list-empty.json")
	assert.ElementsMatch(t, ten, removedCharts(collectPlan(t, c, engine)))
}

func removedCharts(plan chartengine.Plan) []string {
	var removed []string
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok {
			removed = append(removed, a.ChartID)
		}
	}
	return removed
}
