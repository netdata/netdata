// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/scaleio.conf")
	require.NoError(t, err)

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)

	// The health rules use % for percentage and omit units on the boolean alert.
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	alerts := collecttest.ParseHealthAlerts(health)
	require.NotEmpty(t, alerts)
	for i, a := range alerts {
		switch a.Units {
		case "%":
			alerts[i].Units = "percentage"
		case "":
			alerts[i].Units = "boolean"
		}
	}
	require.NoError(
		t,
		collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics, collecttest.HealthAlertsCheck{}),
	)
}

// Keep the same engine across inventory changes, capturing native templates just as JobV2 does.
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

func chartVariables(plan chartengine.Plan) map[string]float64 {
	vars := make(map[string]float64)
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, v := range update.Variables {
				vars[v.Name] = v.Value
			}
		}
	}
	return vars
}

func TestCollector_MissingInstances(t *testing.T) {
	gateway := fixtureGateway(t)
	var missing atomic.Bool
	c := newTestCollector(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g := *gateway
		if missing.Load() {
			g.Instances = client.Instances{}
			g.Statistics.StoragePool = nil
			g.Statistics.Sdc = nil
		}
		g.ServeHTTP(w, r)
	}))
	require.NoError(t, c.Check(t.Context()))
	templates := c.ChartTemplateSet()
	poll := newPoller(t, c)

	// The gateway drops every instance after detection, before the first sample.
	missing.Store(true)
	// Pass the store's series and descriptor retention windows, stopping one poll before rediscovery.
	var first []string
	for i := range 22 {
		plan := poll()
		assert.Same(t, templates, c.ChartTemplateSet())
		var gaps []string
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.RemoveChartAction:
				t.Fatalf("unexpected retirement of %s", a.ChartID)
			case chartengine.UpdateChartAction:
				if strings.HasPrefix(a.ChartID, "system_") {
					continue
				}
				for _, v := range a.Values {
					require.True(t, v.IsEmpty, "%s/%s", a.ChartID, v.Name)
				}
				gaps = append(gaps, a.ChartID)
				assert.Empty(t, a.Variables)
			}
		}
		if i == 0 {
			require.NotEmpty(t, gaps)
			first = gaps
		}
		assert.ElementsMatch(t, first, gaps)
	}

	// Statistics return before rediscovery. Ignore them until the inventory catches up.
	missing.Store(false)
	assert.Empty(t, chartVariables(poll()))
	plan := poll()
	assert.NotEmpty(t, chartVariables(plan))
	var back []string
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok && !strings.HasPrefix(a.ChartID, "system_") {
			for _, v := range a.Values {
				require.False(t, v.IsEmpty)
			}
			back = append(back, a.ChartID)
		}
	}
	assert.ElementsMatch(t, first, back)
	assert.Same(t, templates, c.ChartTemplateSet())

	// A later gap must not replay the last connection state, utilization or thresholds.
	missing.Store(true)
	gap := poll()
	assert.Empty(t, alertInputs(gap))
	assert.Empty(t, chartVariables(gap))
}

func TestCollector_DiscoveryRefresh(t *testing.T) {
	gateway := fixtureGateway(t)
	pool := gateway.Instances.StoragePoolList[0]
	sdc := gateway.Instances.SdcList[0]
	stats := gateway.Statistics.StoragePool[pool.ID]
	stats.MaxCapacityInKb = 200
	stats.CapacityInUseInKb = 70
	gateway.Statistics.StoragePool[pool.ID] = stats
	var discovery atomic.Int32
	c := newTestCollector(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g := *gateway
		// Statistics include these IDs before the first discovery reports them.
		g.Instances = client.Instances{}
		if r.URL.Path == "/api/instances" && discovery.Add(1) > 1 {
			p, d := pool, sdc
			p.SparePercentage, p.CapacityAlertHighThreshold = 20, 75
			d.MdmConnectionState = "Connected"
			if discovery.Load() > 2 {
				p.SparePercentage, p.CapacityAlertHighThreshold = 0, 80
				d.MdmConnectionState = "Disconnected"
			}
			g.Instances.StoragePoolList = []client.StoragePool{p}
			g.Instances.SdcList = []client.Sdc{d}
		}
		g.ServeHTTP(w, r)
	}))
	require.NoError(t, c.Check(t.Context()))
	poll := newPoller(t, c)
	initial := c.ChartTemplateSet()
	for range 3 {
		plan := poll()
		assert.Empty(t, chartVariables(plan))
		assert.Empty(t, alertInputs(plan))
		assert.Same(t, initial, c.ChartTemplateSet())
	}
	plan := poll()
	current := c.ChartTemplateSet()
	assert.NotSame(t, initial, current)
	prefix := "storage_pool_" + pool.ID + "_capacity_alert_"
	vars := map[string]float64{
		prefix + "high_threshold":     75,
		prefix + "critical_threshold": float64(pool.CapacityAlertCriticalThreshold),
	}
	assert.Equal(t, vars, chartVariables(plan))
	// The alert sees 70 / (200 - 40) = 43.75% in hundredths and a connected client.
	assert.Equal(t, map[string]int{"used": 4375, "connected": 1}, alertInputs(plan))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	for range 5 {
		plan = poll()
	}
	vars[prefix+"high_threshold"] = 80
	assert.Equal(t, vars, chartVariables(plan))
	assert.Equal(t, map[string]int{"used": 3500, "connected": 0}, alertInputs(plan))
	assert.Same(t, current, c.ChartTemplateSet())
}

// These two dimensions feed the stock capacity and connection health rules.
func alertInputs(plan chartengine.Plan) map[string]int {
	inputs := make(map[string]int)
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, v := range update.Values {
				if !v.IsEmpty && (v.Name == "used" || v.Name == "connected") {
					inputs[v.Name] = int(v.Int64)
				}
			}
		}
	}
	return inputs
}

// An instance seen only during failed polls must not leave a permanent set of empty charts.
func TestCollector_FailedStatisticsDuringDiscovery(t *testing.T) {
	gateway := fixtureGateway(t)
	var failStats atomic.Bool
	c := newTestCollector(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g := *gateway
		if !failStats.Load() {
			g.Instances = client.Instances{}
		} else if r.URL.Path == "/api/instances/querySelectedStatistics" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		g.ServeHTTP(w, r)
	}))
	require.NoError(t, c.Check(t.Context()))
	poll := newPoller(t, c)
	for range 3 {
		poll()
	}
	initial := c.ChartTemplateSet()
	failStats.Store(true)
	for range 5 {
		_, err := collecttest.CollectScalarSeries(c)
		require.ErrorContains(t, err, "502")
	}
	failStats.Store(false)
	plan := poll()
	assert.Same(t, initial, c.ChartTemplateSet())
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			t.Fatalf("unexpected chart %s after recovery", a.ChartID)
		}
	}
}
