// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"bytes"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/storcli.conf")

	collecttest.AssertConfigSchemaMatchesMetadataWith(
		t,
		"config_schema.json",
		"metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		},
	)
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)

	// Lookups express status as a percentage and sum event rates over the
	// interval. Compare their input units with the source charts.
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		switch {
		case alert.Units == "%" && strings.Contains(alert.Lookup, "percentage"):
			alerts[i].Units = "status"
		case strings.HasPrefix(alert.Lookup, "sum "):
			alerts[i].Units += "/s"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: template,
		}))
}

func TestMetadataDocumentsChartLabels(t *testing.T) {
	var doc struct {
		Modules []struct {
			Metrics struct {
				Scopes []struct {
					Labels  []struct{ Name string }
					Metrics []struct{ Name string }
				}
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(readFile(t, "metadata.yaml"), &doc))
	require.Len(t, doc.Modules, 1)
	want := make(map[string][]string)
	for _, scope := range doc.Modules[0].Metrics.Scopes {
		for _, metric := range scope.Metrics {
			for _, label := range scope.Labels {
				want[metric.Name] = append(want[metric.Name], label.Name)
			}
		}
	}

	seen := map[string]bool{}
	for _, cli := range []*mockCLI{megaRAID(t), {controllers: readFile(t, "testdata/mpt3sas-controllers-info.json")}} {
		c := New()
		c.exec = cli
		plan := collectPlan(t, c, newEngine(t, c))
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.CreateChartAction); ok {
				assert.ElementsMatch(t, want[a.Meta.Context], slices.Collect(maps.Keys(a.Labels)), a.Meta.Context)
				seen[a.Meta.Context] = true
			}
		}
	}
	assert.ElementsMatch(t, slices.Collect(maps.Keys(want)), slices.Collect(maps.Keys(seen)))
}

func TestCollector_DriveRatesAndIdentity(t *testing.T) {
	cli := megaRAID(t)
	cli.drives = bytes.ReplaceAll(cli.drives, []byte(`"Media Error Count": 0`), []byte(`"Media Error Count": 17`))
	cli.drives = bytes.ReplaceAll(cli.drives, []byte(`"Other Error Count": 0`), []byte(`"Other Error Count": 9`))
	cli.drives = bytes.ReplaceAll(
		cli.drives,
		[]byte(`"Predictive Failure Count": 0`),
		[]byte(`"Predictive Failure Count": 3`),
	)
	cli.drives = bytes.ReplaceAll(cli.drives, []byte(`"S.M.A.R.T alert flagged by drive": "No"`),
		[]byte(`"S.M.A.R.T alert flagged by drive": "Yes"`))
	c := New()
	c.exec = cli
	plan := collectPlan(t, c, newEngine(t, c))
	got := readings(t, c)
	assert.Equal(t, map[string]float64{
		"drive_media_errors": 17, "drive_other_errors": 9, "drive_predictive_failures": 3,
		"drive_smart_active": 1, "drive_smart_inactive": 0, "physical_drive_temperature": 28,
	}, got["controller 0 slot 0"])

	slots := map[string]string{}
	var sawRate bool
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			if slot, ok := a.Labels["slot_number"]; ok {
				wwn := a.Labels["wwn"]
				require.NotEmpty(t, wwn)
				assert.Equal(t, map[string]string{
					"controller_number": "0", "enclosure_number": "252", "slot_number": slot,
					"media_type": "HDD", "wwn": wwn,
				}, a.Labels)
				if previous, ok := slots[wwn]; ok {
					assert.Equal(t, previous, slot)
				}
				slots[wwn] = slot
			}
		case chartengine.CreateDimensionAction:
			if strings.HasSuffix(a.ChartMeta.Units, "/s") {
				assert.Equal(t, chartengine.AlgorithmIncremental, a.Algorithm)
				sawRate = true
			} else {
				assert.Equal(t, chartengine.AlgorithmAbsolute, a.Algorithm)
			}
		}
	}
	assert.True(t, sawRate)
	assert.ElementsMatch(t, []string{"0", "1", "3", "4", "5", "7"}, slices.Collect(maps.Values(slots)))
}

func TestCollector_DrivesWithoutSlot(t *testing.T) {
	cli := megaRAID(t)
	// A slot cannot identify a drive when StorCLI omits the enclosure.
	// Drop one WWN as well. That drive must be skipped.
	cli.drives = bytes.ReplaceAll(cli.drives, []byte("252:"), []byte(""))
	cli.drives = bytes.Replace(cli.drives, []byte(`"WWN":`), []byte(`"missing":`), 1)
	c := New()
	c.exec = cli
	plan := collectPlan(t, c, newEngine(t, c))
	drives := make(map[string]bool)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["media_type"] == "HDD" {
			require.NotEmpty(t, a.Labels["wwn"])
			assert.Empty(t, a.Labels["slot_number"])
			drives[a.Labels["wwn"]] = true
		}
	}
	assert.Len(t, drives, 5)
}

func TestCollector_DriveControllerBinding(t *testing.T) {
	cli := megaRAID(t)
	original := cli.drives
	moved := bytes.ReplaceAll(original, []byte(`"Controller": 0`), []byte(`"Controller": 1`))
	moved = bytes.ReplaceAll(moved, []byte("/c0/"), []byte("/c1/"))
	var second struct{ Controllers []json.RawMessage }
	require.NoError(t, json.Unmarshal(moved, &second))
	cli.drives = appendController(t, original, second.Controllers[0])

	c := New()
	c.exec = cli
	require.NoError(t, c.Check(t.Context()))
	engine := newEngine(t, c)
	ids := map[string]bool{}
	for _, action := range collectPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["wwn"] != "" {
			require.Equal(t, "0", a.Labels["controller_number"])
			ids[a.ChartID] = true
		}
	}
	require.NotEmpty(t, ids)

	// A second controller reporting the same WWN must not create another
	// alert instance or feed its readings to the original controller.
	cli.drives = moved
	plan := collectPlan(t, c, engine)
	for _, action := range plan.Actions {
		assert.NotEqual(t, chartengine.ActionCreateChart, action.Kind())
	}
	assertDriveUpdates(t, plan, ids, true)
	cli.drives = original
	assertDriveUpdates(t, collectPlan(t, c, engine), ids, false)
}

func TestCollector_ChartLifecycle(t *testing.T) {
	cli := megaRAID(t)
	c := New()
	c.exec = cli
	require.NoError(t, c.Check(t.Context()))
	engine := newEngine(t, c)

	// All drives vanish between detection and the first scheduled reading.
	original := cli.drives
	cli.drives = []byte(`{"Controllers":[{"Command Status":{"Status":"Success"}}]}`)
	driveIDs := map[string]bool{}
	// Stay absent longer than both chart expiry and the store retention window.
	for cycle := range 22 {
		plan := collectPlan(t, c, engine)
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				require.Zero(t, cycle)
				if a.Labels["wwn"] != "" {
					driveIDs[a.ChartID] = true
				}
			case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
				t.Fatalf("unexpected retirement on cycle %d: %v", cycle, action.Kind())
			}
		}
		require.NotEmpty(t, driveIDs)
		assertDriveUpdates(t, plan, driveIDs, true)
	}

	cli.drives = original
	plan := collectPlan(t, c, engine)
	assertDriveUpdates(t, plan, driveIDs, false)
}

func assertDriveUpdates(t *testing.T, plan chartengine.Plan, ids map[string]bool, empty bool) {
	t.Helper()
	updated := make(map[string]bool)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok && ids[a.ChartID] {
			require.NotEmpty(t, a.Values)
			for _, value := range a.Values {
				assert.Equal(t, empty, value.IsEmpty)
			}
			updated[a.ChartID] = true
		}
	}
	assert.Equal(t, ids, updated)
}

func TestCollector_MissingReadings(t *testing.T) {
	cli := megaRAID(t)
	c := New()
	c.exec = cli
	require.NoError(t, c.Check(t.Context()))
	cli.drives = bytes.ReplaceAll(cli.drives, []byte("28C"), []byte("unknown"))
	cli.drives = bytes.ReplaceAll(cli.drives, []byte(`"Media Error Count": 0`), []byte(`"Media Error Count": "N/A"`))
	cli.controllers = bytes.ReplaceAll(cli.controllers, []byte(`"BBU Status": 0,`), nil)
	cli.controllers = bytes.ReplaceAll(cli.controllers, []byte("34C"), []byte("unknown"))
	require.NoError(t, collectCycle(t.Context(), c))
	got := readings(t, c)
	assert.True(t, math.IsNaN(got["controller 0 slot 0"]["physical_drive_temperature"]))
	assert.True(t, math.IsNaN(got["controller 0 slot 0"]["drive_media_errors"]))
	assert.True(t, math.IsNaN(got["controller 0 bbu 0"]["bbu_temperature"]))
	assert.True(t, math.IsNaN(got["controller 0"]["controller_bbu_healthy"]))
	assert.Equal(t, 27.0, got["controller 0 slot 1"]["physical_drive_temperature"])
	assert.Equal(t, 1.0, got["controller 0"]["controller_health_healthy"])
}

func TestCollector_TemperatureDiscoveredAtCheck(t *testing.T) {
	for name, test := range map[string]struct {
		cli          *mockCLI
		device       string
		metric       string
		removeSensor func(*mockCLI)
	}{
		"ROC": {
			cli: &mockCLI{
				controllers: readFile(t, "testdata/mpt3sas-controllers-info.json"),
			},
			device: "controller 0",
			metric: "controller_roc_temperature",
			removeSensor: func(cli *mockCLI) {
				cli.controllers = bytes.ReplaceAll(cli.controllers, []byte("Present"), []byte("Absent"))
			},
		},
		"drive": {
			cli:    megaRAID(t),
			device: "controller 0 slot 0",
			metric: "physical_drive_temperature",
			removeSensor: func(cli *mockCLI) {
				cli.drives = bytes.ReplaceAll(cli.drives, []byte("28C"), []byte("unknown"))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = test.cli
			require.NoError(t, c.Check(t.Context()))
			original := *test.cli
			test.removeSensor(test.cli)
			require.NoError(t, collectCycle(t.Context(), c))
			assert.True(t, math.IsNaN(readings(t, c)[test.device][test.metric]))

			c = New()
			c.exec = test.cli
			require.NoError(t, c.Check(t.Context()))
			c.exec = &original
			require.NoError(t, collectCycle(t.Context(), c))
			got := readings(t, c)
			require.Contains(t, got, test.device)
			assert.NotContains(t, got[test.device], test.metric)
		})
	}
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
