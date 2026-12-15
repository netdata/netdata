// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"

	"github.com/stretchr/testify/require"
)

// renderedChart is what a materialized chart shows operators, independent of chart and dimension IDs: its context,
// labels, presentation, dimensions with their algorithm and value, and chart variables. A nil value is a gap.
type renderedChart struct {
	Context  string
	Labels   map[string]string
	Title    string
	Family   string
	Units    string
	Type     string
	Priority int
	Dims     []renderedDim
	Vars     []renderedVar
}

type renderedDim struct {
	Name       string
	Algorithm  string
	Multiplier int
	Divisor    int
	Value      *float64
}

type renderedVar struct {
	Name  string
	Value *float64
}

// key identifies a chart by its context and labels.
func (c renderedChart) key() string {
	keys := slices.Sorted(maps.Keys(c.Labels))
	var sb strings.Builder
	sb.WriteString(c.Context)
	for _, k := range keys {
		fmt.Fprintf(&sb, ",%s=%s", k, c.Labels[k])
	}
	return sb.String()
}

func sortRenderedCharts(charts []renderedChart) {
	slices.SortFunc(charts, func(a, b renderedChart) int { return cmp.Compare(a.key(), b.key()) })
}

// measuredCharts keys the charts by key() and keeps what the cycle measured: dimensions and variables with a value,
// and the charts left with a dimension.
func measuredCharts(charts []renderedChart) map[string]renderedChart {
	out := make(map[string]renderedChart)
	for _, ch := range charts {
		ch.Dims = slices.DeleteFunc(slices.Clone(ch.Dims), func(d renderedDim) bool { return d.Value == nil })
		ch.Vars = slices.DeleteFunc(slices.Clone(ch.Vars), func(v renderedVar) bool { return v.Value == nil })
		if len(ch.Dims) > 0 {
			out[ch.key()] = ch
		}
	}
	return out
}

func valueOrNaN(v *float64) float64 {
	if v == nil {
		return math.NaN()
	}
	return *v
}

// chartRenderer applies chartengine plans for the collector's live chart template and store to an in-memory chart
// set, as the job runtime materializes charts, and records what each plan removed.
type chartRenderer struct {
	engine  *chartengine.Engine
	charts  map[string]*renderedChart // by chart ID
	removed []string                  // keys of the charts the last plan removed
}

func newChartRenderer() *chartRenderer {
	return &chartRenderer{charts: make(map[string]*renderedChart)}
}

// plan builds and commits a plan from the store's current committed state and returns copies of the charts it
// updated.
func (r *chartRenderer) plan(t *testing.T, c *Collector) []renderedChart {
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
			ch := &renderedChart{
				Context:  a.Meta.Context,
				Labels:   maps.Clone(a.Labels),
				Title:    a.Meta.Title,
				Family:   a.Meta.Family,
				Units:    a.Meta.Units,
				Type:     string(a.Meta.Type),
				Priority: a.Meta.Priority,
			}
			for _, name := range a.Variables {
				ch.Vars = append(ch.Vars, renderedVar{Name: name})
			}
			r.charts[a.ChartID] = ch
		case chartengine.CreateDimensionAction:
			ch := r.charts[a.ChartID]
			require.NotNil(t, ch, "dimension %s of an unknown chart %s", a.Name, a.ChartID)
			ch.Dims = append(ch.Dims, renderedDim{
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
				i := slices.IndexFunc(ch.Dims, func(d renderedDim) bool { return d.Name == v.Name })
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
				i := slices.IndexFunc(ch.Vars, func(mv renderedVar) bool { return mv.Name == v.Name })
				require.GreaterOrEqual(t, i, 0, "value of an undeclared variable %s", v.Name)
				f := v.Value
				ch.Vars[i].Value = &f
			}
		case chartengine.RemoveDimensionAction:
			ch := r.charts[a.ChartID]
			ch.Dims = slices.DeleteFunc(ch.Dims, func(d renderedDim) bool { return d.Name == a.Name })
		case chartengine.RemoveChartAction:
			if ch := r.charts[a.ChartID]; ch != nil {
				r.removed = append(r.removed, ch.key())
			}
			delete(r.charts, a.ChartID)
		}
	}
	require.NoError(t, attempt.Commit())

	var charts []renderedChart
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
	sortRenderedCharts(charts)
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
