// SPDX-License-Identifier: GPL-3.0-or-later

package tomcat

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ChartLifecycle(t *testing.T) {
	// Without distinct chart ID prefixes, requests for processing_time_x collide with processing time for x.
	const (
		pool    = `<memorypool name="Eden" type="Heap memory" usageCommitted="100" usageUsed="60" usageMax="-1"/>`
		conn    = `<connector name='"x"'><requestInfo requestCount="5" processingTime="11"/></connector>`
		other   = `<connector name='"processing_time_x"'><requestInfo requestCount="7" processingTime="13"/></connector>`
		full    = "<status><jvm>" + pool + "</jvm>" + conn + other + "</status>"
		reduced = "<status>" + other + "</status>"
	)

	var status atomic.Value
	status.Store(full)
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, status.Load().(string))
	})
	engine := collecttest.NewChartEngine(t, c)
	first := collecttest.CollectPlan(t, c, engine)
	var missingContexts, remainingContexts []string
	var poolID string
	var retiring, retained []string
	for _, action := range first.Actions {
		chart, ok := action.(chartengine.CreateChartAction)
		if !ok {
			continue
		}
		switch {
		case chart.Labels["connector_name"] == "x":
			missingContexts = append(missingContexts, chart.Meta.Context)
			retiring = append(retiring, chart.ChartID)
		case chart.Labels["connector_name"] == "processing_time_x":
			remainingContexts = append(remainingContexts, chart.Meta.Context)
			retained = append(retained, chart.ChartID)
		case chart.Labels["mempool_name"] == "Eden":
			assert.Equal(t, "Heap memory", chart.Labels["mempool_type"])
			poolID = chart.ChartID
			retiring = append(retiring, chart.ChartID)
		default:
			retained = append(retained, chart.ChartID)
		}
	}
	require.NotEmpty(t, poolID)
	require.NotEmpty(t, missingContexts)
	require.ElementsMatch(t, missingContexts, remainingContexts)

	// An invalid inventory cannot retire charts or replace the last successful snapshot.
	status.Store("<status/>")
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	value, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("connector_requests", metrix.Labels{"connector_name": "x"})
	require.True(t, ok)
	assert.Equal(t, float64(5), value)

	// Retire missing instances immediately, then keep polling past store retention.
	status.Store(reduced)
	for i := range 12 {
		plan := collecttest.CollectPlan(t, c, engine)
		var removed, updated []string
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.RemoveChartAction:
				removed = append(removed, a.ChartID)
			case chartengine.UpdateChartAction:
				updated = append(updated, a.ChartID)
			}
		}
		if i == 0 {
			assert.ElementsMatch(t, retiring, removed)
		} else {
			assert.Empty(t, removed)
		}
		assert.ElementsMatch(t, retained, updated)
	}

	status.Store(full)
	var recreated, updated []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			recreated = append(recreated, a.ChartID)
		case chartengine.UpdateChartAction:
			updated = append(updated, a.ChartID)
		}
	}
	assert.ElementsMatch(t, retiring, recreated)
	assert.ElementsMatch(t, append(retained, retiring...), updated)
}
