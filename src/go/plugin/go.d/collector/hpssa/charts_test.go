// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import (
	"bytes"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fullReport = `Smart Array P440ar in Slot 0
   Controller Status: OK
   Controller Temperature (C): 47
   Cache Board Present: True
   Cache Status: OK
   Cache Module Temperature (C): 41
   Battery/Capacitor Status: OK

   Array: A
      Interface Type: SATA
      Status: OK
      Array Type: Data

      Logical Drive: 1
         Status: OK
         Disk Name: /dev/sda
         Drive Type: Data

      physicaldrive 1I:1:1
         Status: OK
         Drive Type: Data Drive
         Interface Type: SATA
         Model: disk
         Current Temperature (C): 27
`

func TestCollector_DetectionAndGaps(t *testing.T) {
	cli := &fakeCLI{
		data: []byte(fullReport),
	}
	c := newTestCollector(cli)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// Change the labels, lose the cache and lose both temperature readings between detection and the first poll.
	cli.data = []byte(strings.NewReplacer(
		"SATA", "SAS", "/dev/sda", "/dev/sdb", "Model: disk", "Model: new",
		"Present: True", "Present: False",
		"Temperature (C): 47", "Temperature (C): unavailable",
		"Current Temperature (C): 27", "",
	).Replace(fullReport))
	reference := newTestCollector(&fakeCLI{
		data: []byte(fullReport),
	})
	initial := collecttest.CollectPlan(t, reference, collecttest.NewChartEngine(t, reference))
	want := readings(reference)
	want["0"]["cache_presence_status/present"] = 0
	want["0"]["cache_presence_status/not_present"] = 1

	missing := map[string][]string{
		"0": {"controller_temperature", "cache_temperature", "cache_status_ok", "cache_status_nok",
			"cache_battery_status_ok", "cache_battery_status_nok"},
		"0/A/1/1I:1:1": {"physical_drive_temperature"},
	}
	wantGaps := 0
	for path, names := range missing {
		for _, name := range names {
			delete(want[path], name)
			wantGaps++
		}
	}

	// Continue beyond both chart expiry and the store's stale-series retention.
	for i := range 12 {
		plan := collecttest.CollectPlan(t, c, engine)
		if i == 0 {
			assert.Equal(t, createdCharts(initial), createdCharts(plan))
		} else {
			assert.Empty(t, createdCharts(plan))
		}
		gaps := 0
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.UpdateChartAction:
				for _, value := range a.Values {
					if value.IsEmpty {
						gaps++
					}
				}
			case chartengine.UpdateChartLabelsAction, chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
				t.Fatalf("unexpected chart change: %v", a)
			}
		}

		got := readings(c)
		for path, names := range missing {
			for _, name := range names {
				require.Contains(t, got[path], name)
				assert.True(t, math.IsNaN(got[path][name]), "%s %s", path, name)
				delete(got[path], name)
			}
		}
		assert.Equal(t, wantGaps, gaps)
		assert.Equal(t, want, got)
	}

	cli.data = []byte(fullReport)
	plan := collecttest.CollectPlan(t, c, engine)
	assert.Empty(t, createdCharts(plan))
	assert.Equal(t, readings(reference), readings(c))
}

func TestCollector_FirstReportWithoutSensors(t *testing.T) {
	cli := &fakeCLI{
		data: []byte("Smart Array P440ar in Slot 0\n   Cache Board Present: False\n"),
	}
	c := newTestCollector(cli)
	require.NoError(t, c.Check(t.Context()))
	cli.data = []byte(fullReport)
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	assert.Equal(t, map[string]float64{
		"controller_status/ok": 1, "controller_status/nok": 0,
		"cache_presence_status/present": 1, "cache_presence_status/not_present": 0,
	}, readings(c)["0"])
}

func TestCollector_InventoryChanges(t *testing.T) {
	both := fixture(t, "ssacli-P212_P410i.txt")
	first, _, found := bytes.Cut(both, []byte("Smart Array P410i"))
	require.True(t, found)
	assigned, _, found := bytes.Cut(first, []byte("   Unassigned"))
	require.True(t, found)

	for name, test := range map[string]struct {
		report  []byte
		removed func(map[string]string) bool
	}{
		"controller with all its children": {
			report:  first,
			removed: func(labels map[string]string) bool { return labels["slot"] == "0" },
		},
		"unassigned drives and second controller": {
			report: assigned,
			removed: func(labels map[string]string) bool {
				return labels["slot"] == "0" || labels["array_id"] == "na"
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cli := &fakeCLI{
				data: both,
			}
			c := newTestCollector(cli)
			engine := collecttest.NewChartEngine(t, c)
			initial := createdCharts(collecttest.CollectPlan(t, c, engine))
			removed := make(map[string]map[string]string)
			for id, labels := range initial {
				if test.removed(labels) {
					removed[id] = labels
				}
			}
			require.NotEmpty(t, removed)
			require.Less(t, len(removed), len(initial))

			cli.data = test.report
			for i := range 12 {
				plan := collecttest.CollectPlan(t, c, engine)
				assert.Empty(t, createdCharts(plan))
				var retired []string
				for _, action := range plan.Actions {
					if a, ok := action.(chartengine.RemoveChartAction); ok {
						retired = append(retired, a.ChartID)
					}
				}
				if i == 0 {
					assert.ElementsMatch(t, slices.Collect(maps.Keys(removed)), retired)
				} else {
					assert.Empty(t, retired)
				}
			}
			cli.data = both
			assert.Equal(t, removed, createdCharts(collecttest.CollectPlan(t, c, engine)))
		})
	}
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
