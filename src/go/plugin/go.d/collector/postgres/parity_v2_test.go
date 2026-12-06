// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"maps"
	"math"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestChartManifestV2 renders the collector through its live chart template, a real chartengine and its metric store,
// and compares what operators see per cycle with the V1 golden. Chart and dimension IDs are not compared (V2 derives
// its own); values are compared within a tolerance because V2 keeps floats.
func TestChartManifestV2(t *testing.T) {
	golden := readManifestGolden(t)
	// TestCollector_ActiveSessions checks these rendered charts, which have no V1 golden.
	addedContexts := []string{"postgres.active_sessions", "postgres.db_active_sessions"}
	isAdded := func(ch manifestChart) bool { return slices.Contains(addedContexts, ch.Context) }

	for name, sc := range manifestScenarios {
		t.Run(name, func(t *testing.T) {
			got := runManifestScenario(t, sc, renderManifestCycle(newChartRenderer()))

			want := expectV2Manifest(t, golden[name])
			require.Len(t, got, len(want))
			for i := range want {
				gotV1 := slices.DeleteFunc(got[i], isAdded)
				assertManifestCycle(t, normalizeManifestCycle(want[i]), normalizeManifestCycle(gotV1), i+1)
			}
		})
	}
}

// renderManifestCycle collects one cycle through the job-runtime store cycle and returns the charts its plan
// updated.
func renderManifestCycle(r *chartRenderer) func(t *testing.T, c *Collector) []manifestChart {
	return func(t *testing.T, c *Collector) []manifestChart {
		require.NoError(t, collectCycle(t, c))
		return r.plan(t, c)
	}
}

// expectV2Manifest turns the V1 golden into what V2 must show, applying only the recorded intentional differences.
func expectV2Manifest(t *testing.T, v1 [][]manifestChart) [][]manifestChart {
	t.Helper()
	// Sums of the write_lag column of testdata/v14.4/replication_standby_app_wal_lag.txt. V1 never sent them: it
	// wrote the value under a key its chart did not read.
	writeLagTime := map[string]float64{"walreceiver": 2, "phys-standby2": 0}

	prevXact := make(map[string][2]float64) // previous cycle's committed and rollback totals per chart
	want := make([][]manifestChart, len(v1))
	for i, cycle := range v1 {
		seen := make(map[string][2]float64)
		for _, ch := range cycle {
			ch.Dims = slices.Clone(ch.Dims)
			switch ch.Context {
			case "postgres.transactions_duration", "postgres.queries_duration":
				ch.Type = "heatmap"
				for i, dim := range ch.Dims {
					if dim.Name != "+Inf" {
						bound, err := time.ParseDuration(dim.Name)
						require.NoError(t, err)
						ch.Dims[i].Name = strconv.FormatFloat(bound.Seconds(), 'g', -1, 64)
					}
				}
			case "postgres.db_transactions_ratio":
				// The Agent computed V1's percentage-of-incremental-row; V2 sends the computed percentages.
				cur := [2]float64{*ch.Dims[0].Value, *ch.Dims[1].Value}
				prev, sampled := prevXact[ch.key()]
				seen[ch.key()] = cur
				commit, rollback := 0.0, 0.0
				if sampled {
					dc, dr := max(cur[0]-prev[0], 0), max(cur[1]-prev[1], 0)
					if total := dc + dr; total > 0 {
						commit, rollback = 100*dc/total, 100*dr/total
					}
				}
				ch.Dims[0].Algorithm, ch.Dims[0].Value = "absolute", &commit
				ch.Dims[1].Algorithm, ch.Dims[1].Value = "absolute", &rollback
			case "postgres.replication_app_wal_lag_time":
				v := writeLagTime[ch.Labels["application"]]
				ch.Dims[0].Value = &v
			case "postgres.table_index_cache_io_ratio", "postgres.table_toast_cache_io_ratio",
				"postgres.table_toast_index_cache_io_ratio":
				// V1 charted these computed miss percentages as incremental, so the Agent showed their rate of change.
				ch.Dims[0].Algorithm = "absolute"
			}
			want[i] = append(want[i], ch)
		}
		prevXact = seen
	}
	return want
}

// normalizeManifestCycle drops what a cycle did not measure: dimensions and variables without a value, then charts
// left without dimensions. V1 kept such charts defined; V2 creates a chart with its first value.
func normalizeManifestCycle(cycle []manifestChart) map[string]manifestChart {
	out := make(map[string]manifestChart)
	for _, ch := range cycle {
		ch.Dims = slices.DeleteFunc(slices.Clone(ch.Dims), func(d manifestDim) bool { return d.Value == nil })
		ch.Vars = slices.DeleteFunc(slices.Clone(ch.Vars), func(v manifestVar) bool { return v.Value == nil })
		if len(ch.Dims) == 0 {
			continue
		}
		if len(ch.Vars) == 0 {
			ch.Vars = nil
		}
		out[ch.key()] = ch
	}
	return out
}

func assertManifestCycle(t *testing.T, want, got map[string]manifestChart, cycle int) {
	t.Helper()
	assert.ElementsMatch(t, slices.Collect(maps.Keys(want)), slices.Collect(maps.Keys(got)), "cycle %d: charts", cycle)
	for key, w := range want {
		g, ok := got[key]
		if !ok {
			continue
		}
		wantValues, gotValues := w.values(), g.values()
		w.clearValues()
		g.clearValues()
		assert.Equal(t, w, g, "cycle %d: chart %s", cycle, key)
		if assert.Len(t, gotValues, len(wantValues), "cycle %d: chart %s values", cycle, key) {
			for i := range wantValues {
				assert.InDelta(t, wantValues[i], gotValues[i], 1e-3, "cycle %d: chart %s value %d", cycle, key, i)
			}
		}
	}
}

func (c manifestChart) values() []float64 {
	var vs []float64
	for _, d := range c.Dims {
		vs = append(vs, valueOrNaN(d.Value))
	}
	for _, v := range c.Vars {
		vs = append(vs, valueOrNaN(v.Value))
	}
	return vs
}

func (c *manifestChart) clearValues() {
	for i := range c.Dims {
		c.Dims[i].Value = nil
	}
	for i := range c.Vars {
		c.Vars[i].Value = nil
	}
}

func valueOrNaN(v *float64) float64 {
	if v == nil {
		return math.NaN()
	}
	return *v
}
