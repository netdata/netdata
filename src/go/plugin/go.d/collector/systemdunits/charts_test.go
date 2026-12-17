// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/coreos/go-systemd/v22/dbus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ChartTemplate(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/systemdunits.conf")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, map[string][]string{"unit_state": unitStates})
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	collecttest.AssertHealthAlertsMatchMetadataWith(t, health, metadata, collecttest.HealthAlertsCheck{
		ChartTemplate: template,
	})
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		version       int
		pattern       string
		skipTransient bool
		files         bool
	}{
		"all units and files":                {version: 230, pattern: "*", files: true},
		"legacy local filter":                {version: 229, pattern: "*.service", files: true},
		"legacy all units":                   {version: 229, pattern: "*"},
		"default selection":                  {version: 230, pattern: "*.service"},
		"units and files matching a pattern": {version: 230, pattern: "*.service", files: true},
		"skip transient":                     {version: 230, pattern: "*", skipTransient: true},
		"nothing matches":                    {version: 230, pattern: "*.missing"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c, conn := newTestCollector(t, tt.version)
			c.Include = []string{tt.pattern}
			c.CollectUnitFiles = tt.files
			c.IncludeUnitFiles = []string{tt.pattern}
			c.SkipTransient = tt.skipTransient
			conn.transient = map[string]bool{"user@1000.service": true}
			conn.units = append(slices.Clone(conn.units), dbus.UnitStatus{Name: "data.swap", LoadState: "loaded", ActiveState: "failed"})
			engine := newEngine(t, c)
			plan := collectPlan(t, c, engine)
			// Compare the actual chart labels and values to the source records. Include
			// the unit type in the key: a service and socket can share a name.
			want := make(map[string]string)
			for _, u := range conn.units {
				if ok, _ := filepath.Match(tt.pattern, u.Name); !ok || u.LoadState != "loaded" || tt.skipTransient && conn.transient[u.Name] {
					continue
				}
				want[strings.ReplaceAll(u.Name, `\x2d`, "-")] = u.ActiveState
			}
			if tt.files && tt.version >= 230 {
				for _, file := range conn.unitFiles {
					base := filepath.Base(file.Path)
					if ok, _ := filepath.Match(tt.pattern, base); ok {
						want["file:"+base] = file.Type
					}
				}
			}
			assert.Equal(t, want, chartStates(t, plan))
			if len(want) > 0 {
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			}
		})
	}
}

func TestCollector_ChartLifecycle(t *testing.T) {
	c, conn := newTestCollector(t, 230)
	c.CollectUnitFiles = true
	c.CollectUnitFilesEvery = 0
	conn.units = []dbus.UnitStatus{{Name: "sample.service", LoadState: "loaded", ActiveState: "active"}}
	conn.unitFiles = []dbus.UnitFile{{Path: "/lib/systemd/system/sample.service", Type: "enabled-runtime"}}
	engine := newEngine(t, c)
	require.NoError(t, c.Check(t.Context()))
	first := collectPlan(t, c, engine)
	require.Equal(t, map[string]string{"sample.service": "active", "file:sample.service": "enabled-runtime"}, chartStates(t, first))
	var unitID, fileID string
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			if a.Labels["unit_name"] != "" {
				unitID = a.ChartID
			} else {
				fileID = a.ChartID
			}
		}
	}
	require.NotEmpty(t, unitID)
	require.NotEmpty(t, fileID)

	conn.errOnListUnits = true
	require.Error(t, collectCycle(t, c))
	conn.errOnListUnits = false
	conn.errOnListUnitFiles = true
	conn.units[0].ActiveState = "failed"
	for range 12 {
		plan := collectPlan(t, c, engine)
		assert.Equal(t, []string{"failed"}, activeStates(t, plan, unitID))
		for _, v := range updates(t, plan, fileID) {
			assert.True(t, v.IsEmpty, v.Name)
		}
		for _, a := range plan.Actions {
			assert.Equal(t, chartengine.ActionUpdateChart, a.Kind())
		}
	}
	// A successful unit list must retire the last unit even during a file outage.
	units := conn.units
	conn.units = nil
	missing := collectPlan(t, c, engine)
	assert.Equal(t, []string{unitID}, removedCharts(missing))
	for _, v := range updates(t, missing, fileID) {
		assert.True(t, v.IsEmpty, v.Name)
	}
	require.ErrorContains(t, collectCycle(t, c), "ListUnitFilesByPatterns")

	conn.units = units
	conn.errOnListUnitFiles = false
	conn.unitFiles[0].Type = "MASKED"
	recovered := collectPlan(t, c, engine)
	assert.Equal(t, []string{"masked"}, activeStates(t, recovered, fileID))
	assert.Equal(t, map[string]string{"sample.service": "failed"}, chartStates(t, recovered))
	assert.Equal(t, conn.closeCalls+1, conn.connectCalls)

	files := conn.unitFiles
	conn.units, conn.unitFiles = nil, nil
	empty := collectPlan(t, c, engine)
	assert.ElementsMatch(t, []string{unitID, fileID}, removedCharts(empty))
	conn.units, conn.unitFiles = units, files
	again := collectPlan(t, c, engine)
	assert.Equal(t, map[string]string{"sample.service": "failed", "file:sample.service": "masked"}, chartStates(t, again))
}

func TestCollector_UnitFileMissingAfterCheck(t *testing.T) {
	c, conn := newTestCollector(t, 230)
	c.CollectUnitFiles = true
	c.CollectUnitFilesEvery = 0
	conn.unitFiles = []dbus.UnitFile{{Path: "/lib/systemd/system/sample.service", Type: "enabled"}}
	engine := newEngine(t, c)
	require.NoError(t, c.Check(t.Context()))

	conn.errOnListUnitFiles = true
	first := collectPlan(t, c, engine)
	var fileID string
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["unit_file_name"] == "sample.service" {
			fileID = a.ChartID
		}
	}
	require.NotEmpty(t, fileID)
	for _, v := range updates(t, first, fileID) {
		assert.True(t, v.IsEmpty, v.Name)
	}
	conn.errOnListUnitFiles = false
	assert.Equal(t, []string{"enabled"}, activeStates(t, collectPlan(t, c, engine), fileID))
}

func TestCollector_UnitFileProbeFailure(t *testing.T) {
	c, conn := newTestCollector(t, 230)
	c.CollectUnitFiles = true
	conn.errOnListUnitFiles = true
	engine := newEngine(t, c)
	require.ErrorContains(t, c.Check(t.Context()), "ListUnitFilesByPatterns")
	plan := collectPlan(t, c, engine)
	states := chartStates(t, plan)
	require.NotEmpty(t, states)
	for key := range states {
		assert.False(t, strings.HasPrefix(key, "file:"))
	}
}

func TestCollector_UnknownStates(t *testing.T) {
	c, conn := newTestCollector(t, 229)
	conn.units = []dbus.UnitStatus{{Name: "sample.service", LoadState: "loaded", ActiveState: "reloading"}}
	plan := collectPlan(t, c, newEngine(t, c))
	assert.Equal(t, map[string]string{"sample.service": ""}, chartStates(t, plan))
	c, conn = newTestCollector(t, 230)
	c.CollectUnitFiles = true
	conn.units = nil
	conn.unitFiles = []dbus.UnitFile{{Path: "/lib/systemd/system/sample.service", Type: "unexpected"}}
	plan = collectPlan(t, c, newEngine(t, c))
	assert.Equal(t, map[string]string{"file:sample.service": ""}, chartStates(t, plan))
}

func newEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	require.NoError(t, c.Init(t.Context()))
	e, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, e.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return e
}

func collectPlan(t *testing.T, c *Collector, e *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t, c))
	attempt, err := e.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

func chartStates(t *testing.T, plan chartengine.Plan) map[string]string {
	t.Helper()
	states := make(map[string]string)
	for _, action := range plan.Actions {
		a, ok := action.(chartengine.CreateChartAction)
		if !ok {
			continue
		}
		var key string
		if name, ok := a.Labels["unit_name"]; ok {
			assert.Equal(t, map[string]string{"unit_name": name}, a.Labels)
			typ := strings.TrimSuffix(strings.TrimPrefix(a.Meta.Context, "systemd."), "_unit_state")
			key = name + "." + typ
		} else {
			name := a.Labels["unit_file_name"]
			assert.Equal(t, map[string]string{"unit_file_name": name, "unit_file_type": strings.TrimPrefix(filepath.Ext(name), ".")}, a.Labels)
			key = "file:" + name
		}
		require.NotContains(t, states, key)
		active := activeStates(t, plan, a.ChartID)
		require.LessOrEqual(t, len(active), 1, key)
		states[key] = strings.Join(active, ",")
	}
	return states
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

func updates(t *testing.T, plan chartengine.Plan, id string) []chartengine.UpdateDimensionValue {
	t.Helper()
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok && a.ChartID == id {
			require.NotEmpty(t, a.Values)
			return a.Values
		}
	}
	t.Fatalf("no update for %s", id)
	return nil
}

func activeStates(t *testing.T, plan chartengine.Plan, id string) []string {
	t.Helper()
	var active []string
	for _, v := range updates(t, plan, id) {
		assert.False(t, v.IsEmpty, v.Name)
		if v.Int64 != 0 {
			assert.Equal(t, int64(1), v.Int64)
			active = append(active, v.Name)
		}
	}
	return active
}
