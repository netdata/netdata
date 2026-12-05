// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"maps"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"

	"github.com/stretchr/testify/require"
)

// chartRenderer applies chartengine plans for the collector's live chart template and store to an in-memory chart
// set, as the job runtime materializes charts, and records what each plan removed.
type chartRenderer struct {
	engine  *chartengine.Engine
	charts  map[string]*manifestChart // by chart ID
	removed []string                  // manifestChart keys removed by the last plan
}

func newChartRenderer() *chartRenderer {
	return &chartRenderer{charts: make(map[string]*manifestChart)}
}

// plan builds and commits a plan from the store's current committed state and returns copies of the charts it
// updated.
func (r *chartRenderer) plan(t *testing.T, c *Collector) []manifestChart {
	t.Helper()
	if r.engine == nil {
		engine, err := chartengine.New()
		require.NoError(t, err)
		require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
		r.engine = engine
	}
	r.removed = r.removed[:0]

	attempt, err := r.engine.PreparePlan(c.MetricStore().Read(metrix.ReadFlatten()))
	require.NoError(t, err)

	updated := make(map[string]bool)
	for _, action := range attempt.Plan().Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			ch := &manifestChart{
				Context:  a.Meta.Context,
				Labels:   maps.Clone(a.Labels),
				Title:    a.Meta.Title,
				Family:   a.Meta.Family,
				Units:    a.Meta.Units,
				Type:     string(a.Meta.Type),
				Priority: a.Meta.Priority,
			}
			for _, name := range a.Variables {
				ch.Vars = append(ch.Vars, manifestVar{Name: name})
			}
			r.charts[a.ChartID] = ch
		case chartengine.CreateDimensionAction:
			ch := r.charts[a.ChartID]
			require.NotNil(t, ch, "dimension %s of an unknown chart %s", a.Name, a.ChartID)
			ch.Dims = append(ch.Dims, manifestDim{
				Name:       a.Name,
				Algorithm:  string(a.Algorithm),
				Multiplier: a.Multiplier,
				Divisor:    a.Divisor,
			})
		case chartengine.UpdateChartLabelsAction:
			r.charts[a.ChartID].Labels = maps.Clone(a.Labels)
		case chartengine.UpdateChartAction:
			ch := r.charts[a.ChartID]
			require.NotNil(t, ch, "update of an unknown chart %s", a.ChartID)
			updated[a.ChartID] = true
			for i := range ch.Dims {
				ch.Dims[i].Value = nil
			}
			for _, v := range a.Values {
				i := slices.IndexFunc(ch.Dims, func(d manifestDim) bool { return d.Name == v.Name })
				require.GreaterOrEqual(t, i, 0, "value of an unknown dimension %s", v.Name)
				if v.IsEmpty {
					continue
				}
				f := float64(v.Int64)
				if v.IsFloat {
					f = v.Float64
				}
				ch.Dims[i].Value = &f
			}
			for i := range ch.Vars {
				ch.Vars[i].Value = nil
			}
			for _, v := range a.Variables {
				i := slices.IndexFunc(ch.Vars, func(mv manifestVar) bool { return mv.Name == v.Name })
				require.GreaterOrEqual(t, i, 0, "value of an undeclared variable %s", v.Name)
				f := v.Value
				ch.Vars[i].Value = &f
			}
		case chartengine.RemoveDimensionAction:
			ch := r.charts[a.ChartID]
			ch.Dims = slices.DeleteFunc(ch.Dims, func(d manifestDim) bool { return d.Name == a.Name })
		case chartengine.RemoveChartAction:
			if ch := r.charts[a.ChartID]; ch != nil {
				r.removed = append(r.removed, ch.key())
			}
			delete(r.charts, a.ChartID)
		}
	}
	require.NoError(t, attempt.Commit())

	var charts []manifestChart
	for id, ch := range r.charts {
		if !updated[id] {
			continue
		}
		cp := *ch
		cp.Labels = maps.Clone(ch.Labels)
		cp.Dims = slices.Clone(ch.Dims)
		cp.Vars = slices.Clone(ch.Vars)
		charts = append(charts, cp)
	}
	sortManifestCharts(charts)
	return charts
}

// live returns the keys of the charts currently materialized for a context.
func (r *chartRenderer) live(context string) []string {
	var keys []string
	for _, ch := range r.charts {
		if ch.Context == context {
			keys = append(keys, ch.key())
		}
	}
	slices.Sort(keys)
	return keys
}
