// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestChartTemplate(t *testing.T) {
	c := New()
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
}

func TestCollector_ProbeGaps(t *testing.T) {
	c, m := mockCollector(t)
	expectXE(t, m)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// Only one reading survives the probe. No value from Check may be repeated.
	expectRows(t, m, []byte("METRIC_NAME|VALUE\nSession Count|8"), nil, nil, nil)
	plan := collecttest.CollectPlan(t, c, engine)
	var values []int64
	var waitChart string
	var spaceCharts []string
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			if a.Labels["wait_class"] == "System I/O" {
				waitChart = a.ChartID
			}
			if a.Labels["tablespace"] == "SYSTEM" {
				spaceCharts = append(spaceCharts, a.ChartID)
				assert.Equal(t, "enabled", a.Labels["autoextend_status"])
			}
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if !v.IsEmpty {
					values = append(values, v.Int64)
				}
			}
		}
	}
	assert.Equal(t, []int64{8000}, values)
	assert.NotEmpty(t, waitChart)
	assert.Len(t, spaceCharts, 2)

	// Go beyond both the engine's default expiry and the store's series retention.
	for range 12 {
		expectRows(t, m, dataVer2130XESysMetric, nil, nil, nil)
		plan = collecttest.CollectPlan(t, c, engine)
		for _, action := range plan.Actions {
			assert.IsType(t, chartengine.UpdateChartAction{}, action)
		}
	}
	assert.Empty(t, c.metrics.spaceLabels, "missing tablespaces must leave the label cache")
	expectXE(t, m)
	plan = collecttest.CollectPlan(t, c, engine)
	var recovered []string
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		require.True(t, ok, "unexpected chart action %T", action)
		recovered = append(recovered, update.ChartID)
		for _, v := range update.Values {
			assert.False(t, v.IsEmpty, update.ChartID)
		}
	}

	assert.Contains(t, recovered, waitChart)
	assert.Subset(t, recovered, spaceCharts)
}

func TestCollector_TablespaceChartCollision(t *testing.T) {
	c, m := mockCollector(t)
	engine := collecttest.NewChartEngine(t, c)
	expectRows(t, m, nil, nil, nil, []byte(`TABLESPACE_NAME|AUTOEXTEND_STATUS|USED_BYTES|ALLOCATED_BYTES|MAX_BYTES
A.B|NO|80|100|100
A_B|NO|65|100|100`))
	plan := collecttest.CollectPlan(t, c, engine)
	// The two names share a chart ID. The engine sums the percentage as well as the bytes.
	got := make(map[string]int64)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok {
			for _, v := range a.Values {
				if !v.IsEmpty {
					require.NotContains(t, got, v.Name)
					got[v.Name] = v.Int64
				}
			}
		}
	}
	assert.Equal(t, map[string]int64{"used": 145, "avail": 55, "utilization": 145000}, got)
}

func TestCollector_TablespaceAutoextendChange(t *testing.T) {
	c, m := mockCollector(t)
	engine := collecttest.NewChartEngine(t, c)
	const header = "TABLESPACE_NAME|AUTOEXTEND_STATUS|USED_BYTES|ALLOCATED_BYTES|MAX_BYTES\n"
	expectRows(t, m, nil, nil, nil, []byte(header+"DATA|NO|50|100|200"))
	first := collecttest.CollectPlan(t, c, engine)
	var ids []string
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["tablespace"] == "DATA" {
			assert.Equal(t, "disabled", a.Labels["autoextend_status"])
			ids = append(ids, a.ChartID)
		}
	}
	require.Len(t, ids, 2)
	expectRows(t, m, nil, nil, nil, []byte(header+"DATA|YES|50|100|200"))
	second := collecttest.CollectPlan(t, c, engine)
	var changed []string
	var utilization int64
	for _, action := range second.Actions {
		switch a := action.(type) {
		case chartengine.UpdateChartLabelsAction:
			assert.Equal(t, "enabled", a.Labels["autoextend_status"])
			changed = append(changed, a.ChartID)
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if v.Name == "utilization" {
					utilization = v.Int64
				}
			}
		default:
			t.Errorf("unexpected action %T", action)
		}
	}
	assert.ElementsMatch(t, ids, changed)
	assert.Equal(t, int64(25000), utilization)
}
