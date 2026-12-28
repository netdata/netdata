// SPDX-License-Identifier: GPL-3.0-or-later

package chartengine

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func TestOptionalFamilyAdmissionBeforeDimensionLimit(t *testing.T) {
	e, err := New()
	require.NoError(t, err)
	require.NoError(t, e.LoadYAML([]byte(`
version: v1
groups:
  - family: Test
    metrics: [usage_a, usage_b]
    charts:
      - id: load
        title: Load
        context: test.load
        units: values
        lifecycle:
          dimensions:
            max_dims: 1
        dimensions:
          - selector: usage_a
            name: a
          - selector: usage_b
            name: b
`), 1))
	st := metrix.NewCollectorStore()
	cycle := mustCycleController(t, st)
	g := st.Write().SnapshotMeter("").MeasureSetGauge("usage", metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{Name: "a"}, metrix.MeasureFieldSpec{Name: "b"}))
	poll := func(values map[string]float64) map[string]bool {
		t.Helper()
		cycle.BeginCycle()
		g.ObserveOptional(values)
		require.NoError(t, cycle.CommitCycleSuccess())
		p, err := buildPlan(e, st.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		got := map[string]bool{}
		for _, action := range p.Actions {
			if up, ok := action.(UpdateChartAction); ok {
				for _, val := range up.Values {
					got[val.Name] = val.IsEmpty
				}
			}
		}

		return got
	}
	require.Equal(t, map[string]bool{"a": true}, poll(map[string]float64{"a": math.NaN(), "b": 7}))
	// The finite field admits the family even when the planner drops that dimension.
	require.Equal(t, map[string]bool{"a": true}, poll(nil))
	require.Equal(t, map[string]bool{"a": false}, poll(map[string]float64{"a": 3, "b": 7}))
	require.Equal(t, map[string]bool{"a": true}, poll(nil))
}
