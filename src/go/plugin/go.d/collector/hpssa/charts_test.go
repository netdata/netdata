// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import (
	"bytes"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Hardware keeps the charts and labels of its first report. Readings that ssacli stops reporting become gaps.
func TestCollector_MissingReadings(t *testing.T) {
	cli := &fakeSsacli{
		report: []byte(healthyReport),
	}
	c := newTestCollector(cli)
	require.NoError(t, c.Check(t.Context()))

	// The cache module, both temperatures and the first labels disappear between detection and the first collection.
	cli.report = []byte(strings.NewReplacer(
		"SATA", "SAS",
		"/dev/sda", "/dev/sdb",
		"Model: disk", "Model: new",
		"Cache Board Present: True", "Cache Board Present: False",
		"Controller Temperature (C): 47", "Controller Temperature (C): unavailable",
		"         Current Temperature (C): 27\n", "",
	).Replace(healthyReport))
	engine := collecttest.NewChartEngine(t, c)
	first := collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, chartsOf(t, []byte(healthyReport)), createdCharts(first))
	wantGaps := map[string][]string{
		"0": {
			"cache_battery_status_nok", "cache_battery_status_ok", "cache_status_nok", "cache_status_ok",
			"cache_temperature", "controller_temperature",
		},
		"0/A/1/1I:1:1": {"physical_drive_temperature"},
	}
	assert.Equal(t, wantGaps, gaps(c))
	assert.Equal(t, 0.0, readings(c)["0"]["cache_presence_status/present"])
	assert.Equal(t, 1.0, readings(c)["0"]["cache_presence_status/not_present"])

	// More polls than the charts survive without an update.
	for range 3 {
		requireSameCharts(t, collecttest.CollectPlan(t, c, engine))
		assert.Equal(t, wantGaps, gaps(c))
	}

	cli.report = []byte(healthyReport)
	requireSameCharts(t, collecttest.CollectPlan(t, c, engine))
	assert.Empty(t, gaps(c))
}

// Readings that the first report lacks get no charts later.
func TestCollector_FirstReportWithoutSensors(t *testing.T) {
	cli := &fakeSsacli{
		report: []byte("Smart Array P440ar in Slot 0\n   Cache Board Present: False\n"),
	}
	c := newTestCollector(cli)
	require.NoError(t, c.Check(t.Context()))

	cli.report = []byte(healthyReport)
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	assert.Equal(t, map[string]float64{
		"controller_status/ok":              1,
		"controller_status/nok":             0,
		"cache_presence_status/present":     1,
		"cache_presence_status/not_present": 0,
	}, readings(c)["0"])
}

// Other hardware in the same place gets its own labels, and so does everything below it.
func TestCollector_ReplacedHardware(t *testing.T) {
	for name, replacement := range map[string]*strings.Replacer{
		"controller": strings.NewReplacer("P440ar", "P840", "SATA", "SAS", "/dev/sda", "/dev/sdb"),
		"logical drive": strings.NewReplacer("Logical Drive: 1", "Logical Drive: 2", "/dev/sda", "/dev/sdb",
			"Model: disk", "Model: new"),
	} {
		t.Run(name, func(t *testing.T) {
			cli := &fakeSsacli{
				report: []byte(healthyReport),
			}
			c := newTestCollector(cli)
			require.NoError(t, c.Check(t.Context()))

			cli.report = []byte(replacement.Replace(healthyReport))
			plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			assert.Equal(t, chartsOf(t, cli.report), createdCharts(plan))
		})
	}
}

// Hardware missing from a successful report loses its charts at once, and gets them back when it returns.
func TestCollector_RemovedHardware(t *testing.T) {
	all := readFixture(t, "ssacli-P212_P410i.txt")
	withoutP410i, _, found := bytes.Cut(all, []byte("Smart Array P410i"))
	require.True(t, found)
	withoutUnassigned, _, found := bytes.Cut(withoutP410i, []byte("   Unassigned"))
	require.True(t, found)

	for name, tc := range map[string]struct {
		report  []byte
		removed func(labels map[string]string) bool
	}{
		"controller": {
			report:  withoutP410i,
			removed: func(labels map[string]string) bool { return labels["slot"] == "0" },
		},
		"controller and unassigned drives of the other": {
			report: withoutUnassigned,
			removed: func(labels map[string]string) bool {
				return labels["slot"] == "0" || labels["array_id"] == "na"
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cli := &fakeSsacli{
				report: all,
			}
			c := newTestCollector(cli)
			engine := collecttest.NewChartEngine(t, c)
			created := createdCharts(collecttest.CollectPlan(t, c, engine))
			wantRemoved := make(map[string]map[string]string)
			for id, labels := range created {
				if tc.removed(labels) {
					wantRemoved[id] = labels
				}
			}
			require.NotEmpty(t, wantRemoved)
			require.Less(t, len(wantRemoved), len(created))

			cli.report = tc.report
			plan := collecttest.CollectPlan(t, c, engine)
			removed := make(map[string]map[string]string)
			for _, action := range plan.Actions {
				if a, ok := action.(chartengine.RemoveChartAction); ok {
					removed[a.ChartID] = created[a.ChartID]
				}
			}
			assert.Equal(t, wantRemoved, removed)
			assert.Empty(t, createdCharts(plan))

			cli.report = all
			assert.Equal(t, wantRemoved, createdCharts(collecttest.CollectPlan(t, c, engine)))
		})
	}
}

// chartsOf returns the labels of the charts a new job creates for the report, by chart ID.
func chartsOf(t *testing.T, report []byte) map[string]map[string]string {
	t.Helper()
	c := newTestCollector(&fakeSsacli{
		report: report,
	})
	return createdCharts(collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)))
}

func createdCharts(plan chartengine.Plan) map[string]map[string]string {
	charts := make(map[string]map[string]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			charts[a.ChartID] = a.Labels
		}
	}
	return charts
}

func requireSameCharts(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction, chartengine.RemoveChartAction, chartengine.RemoveDimensionAction,
			chartengine.UpdateChartLabelsAction:
			require.Failf(t, "unexpected chart change", "%+v", a)
		}
	}
}

// gaps returns the names of the unavailable readings by device path (see readings).
func gaps(c *Collector) map[string][]string {
	missing := make(map[string][]string)
	for path, values := range readings(c) {
		for name, value := range values {
			if math.IsNaN(value) {
				missing[path] = append(missing[path], name)
			}
		}
		slices.Sort(missing[path])
	}
	return missing
}
