// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var updateV1Manifest = flag.Bool("update-v1-manifest", false, "rewrite "+v1ManifestPath+" from the V1 collector")

// TestChartManifestV1 renders the V1 collector the way the V1 job renderer sends it (jobruntime/job_v1_render.go:
// a dimension's wire name is its Name, or its ID when the name is empty) and checks it against the golden.
func TestChartManifestV1(t *testing.T) {
	got := make(map[string][][]manifestChart)
	for name, sc := range manifestScenarios {
		got[name] = runManifestScenario(t, sc, renderV1Cycle)
	}

	if *updateV1Manifest {
		data, err := json.MarshalIndent(got, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(v1ManifestPath, append(data, '\n'), 0o644))
		return
	}
	assert.Equal(t, readManifestGolden(t), got)
}

func renderV1Cycle(_ *testing.T, c *Collector) []manifestChart {
	mx := c.Collect(context.Background())

	var charts []manifestChart
	for _, ch := range *c.Charts() {
		if ch.Obsolete {
			continue
		}
		mc := manifestChart{
			Context:  ch.Ctx,
			Labels:   make(map[string]string),
			Title:    ch.Title,
			Family:   ch.Fam,
			Units:    ch.Units,
			Type:     string(ch.Type),
			Priority: ch.Priority,
		}
		if mc.Type == "" {
			mc.Type = string(collectorapi.Line)
		}
		for _, l := range ch.Labels {
			mc.Labels[l.Key] = l.Value
		}
		for _, d := range ch.Dims {
			name := d.Name
			if name == "" {
				name = d.ID
			}
			algo := string(d.Algo)
			if algo == "" {
				algo = string(collectorapi.Absolute)
			}
			md := manifestDim{Name: name, Algorithm: algo, Multiplier: max(d.Mul, 1), Divisor: max(d.Div, 1)}
			if v, ok := mx[d.ID]; ok {
				f := float64(v)
				md.Value = &f
			}
			mc.Dims = append(mc.Dims, md)
		}
		for _, v := range ch.Vars {
			name := v.Name
			if name == "" {
				name = v.ID
			}
			mv := manifestVar{Name: name}
			if val, ok := mx[v.ID]; ok {
				f := float64(val)
				mv.Value = &f
			}
			mc.Vars = append(mc.Vars, mv)
		}
		charts = append(charts, mc)
	}
	return charts
}
