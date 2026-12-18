// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestTablespaceUsage(t *testing.T) {
	c, m := mockCollector(t)
	spaces := []byte(`TABLESPACE_NAME|TABLESPACE_TYPE|AUTOEXTEND_STATUS|USED_BYTES|ALLOCATED_BYTES|MAX_BYTES
 FIXED|PERMANENT|NO|25|100|1000
 GROW|PERMANENT|YES|40|100|200
 MIX|UNDO|MIXED (1/2)|30|100|150
 OVER|PERMANENT|NO|110|100|100
 EMPTY|PERMANENT|YES|0|0|0
 TEMP|TEMPORARY|YES|40|100|200`)
	expectRows(t, m, nil, nil, nil, spaces)
	s, err := c.collect(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string]tablespace{
		"FIXED": {autoextend: "disabled", used: 25, available: 75, utilization: 25000},
		"GROW":  {autoextend: "enabled", used: 40, available: 160, utilization: 20000},
		"MIX":   {autoextend: "mixed", used: 30, available: 120, utilization: 20000},
		"OVER":  {autoextend: "disabled", used: 100, available: 0, utilization: 100000},
		"EMPTY": {autoextend: "enabled"},
	}, s.tablespaces)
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
