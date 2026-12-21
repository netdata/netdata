// SPDX-License-Identifier: GPL-3.0-or-later

package chartengine

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine/internal/program"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChartLabelAccumulatorIntersectsLabels(t *testing.T) {
	tests := map[string]struct {
		observed []map[string]string
		want     map[string]string
	}{
		"auto intersection keeps only common labels and excludes dimension key": {
			observed: []map[string]string{
				{
					collectJobLabel:  "mysql-local",
					"env":            "prod",
					"instance":       "db1",
					"mode":           "read",
					"region":         "us",
					"selector_fixed": "x",
				},
				{
					collectJobLabel:  "mysql-local",
					"env":            "prod",
					"instance":       "db1",
					"mode":           "write",
					"region":         "us",
					"selector_fixed": "x",
				},
				{
					collectJobLabel:  "mysql-local",
					"env":            "prod",
					"instance":       "db1",
					"mode":           "read",
					"region":         "eu",
					"selector_fixed": "x",
				},
			},
			want: map[string]string{
				"env":      "prod",
				"instance": "db1",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			chart := program.Chart{
				Identity: program.ChartIdentity{
					InstanceByLabels: []program.InstanceLabelSelector{
						{Key: "instance"},
					},
				},
				Labels: program.LabelPolicy{
					Mode: program.PromotionModeAutoIntersection,
					Exclusions: program.LabelExclusions{
						SelectorConstrainedKeys: []string{"selector_fixed"},
					},
				},
			}

			acc := newChartLabelAccumulator(compileChartLabelPolicy(chart))
			require.NotNil(t, acc)

			for _, labels := range tc.observed {
				err := acc.observe(sortedLabelView(labels), "mode", "")
				require.NoError(t, err)
			}

			got := acc.materialize()
			assert.Equal(t, tc.want, got)
			assert.NotContains(t, got, "mode")
			assert.NotContains(t, got, "selector_fixed")
			assert.NotContains(t, got, collectJobLabel)
		})
	}
}

func TestChartLabelAccumulatorIntersectsEmptyLabelSet(t *testing.T) {
	tests := map[string]struct {
		mode     program.PromotionMode
		promoted []string
		observed []map[string]string
	}{
		"automatic labeled then empty": {
			mode: program.PromotionModeAutoIntersection,
			observed: []map[string]string{
				{"region": "eu"},
				{},
			},
		},
		"automatic empty then labeled": {
			mode: program.PromotionModeAutoIntersection,
			observed: []map[string]string{
				{},
				{"region": "eu"},
			},
		},
		"explicit labeled then empty": {
			mode:     program.PromotionModeExplicitIntersection,
			promoted: []string{"region"},
			observed: []map[string]string{
				{"region": "eu"},
				{},
			},
		},
		"explicit empty then labeled": {
			mode:     program.PromotionModeExplicitIntersection,
			promoted: []string{"region"},
			observed: []map[string]string{
				{},
				{"region": "eu"},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			chart := program.Chart{
				Labels: program.LabelPolicy{
					Mode:        tc.mode,
					PromoteKeys: tc.promoted,
				},
			}
			acc := newChartLabelAccumulator(compileChartLabelPolicy(chart))

			for _, labels := range tc.observed {
				require.NoError(t, acc.observe(sortedLabelView(labels), "", ""))
			}

			assert.Empty(t, acc.materialize())
		})
	}
}

func TestChartLabelAccumulatorOptionalIdentityLabels(t *testing.T) {
	tests := map[string]struct {
		labels map[string]string
		want   map[string]string
	}{
		"absent optional label": {
			labels: map[string]string{"region": "eu"},
			want:   map[string]string{"region": "eu"},
		},
		"blank optional label is omitted": {
			labels: map[string]string{"pid": "  ", "region": "eu"},
			want:   map[string]string{"region": "eu"},
		},
		"present optional label is identity": {
			labels: map[string]string{"pid": "1234", "region": "eu"},
			want:   map[string]string{"pid": "1234", "region": "eu"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			chart := program.Chart{
				Identity: program.ChartIdentity{OptionalByLabels: []string{"pid"}},
				Labels:   program.LabelPolicy{Mode: program.PromotionModeAutoIntersection},
			}
			acc := newChartLabelAccumulator(compileChartLabelPolicy(chart))
			require.NoError(t, acc.observe(sortedLabelView(tc.labels), "", ""))
			assert.Equal(t, tc.want, acc.materialize())
		})
	}
}

func TestChartLabelAccumulatorExplicitEmptyKeepsIdentityOnly(t *testing.T) {
	chart := program.Chart{
		Identity: program.ChartIdentity{
			InstanceByLabels: []program.InstanceLabelSelector{{Key: "instance"}},
		},
		Labels: program.LabelPolicy{Mode: program.PromotionModeExplicitIntersection},
	}
	acc := newChartLabelAccumulator(compileChartLabelPolicy(chart))
	require.NoError(t, acc.observe(sortedLabelView(map[string]string{
		collectJobLabel: "service-local",
		"instance":      "node-1",
		"owner":         "owner-a",
		"region":        "region-a",
	}), "", ""))

	assert.Equal(t, map[string]string{"instance": "node-1"}, acc.materialize())
}

func TestCompileInstanceLabelPlanExcludeWinsRegardlessOfTokenOrder(t *testing.T) {
	tests := map[string]struct {
		selectors []program.InstanceLabelSelector
	}{
		"exclude after explicit": {
			selectors: []program.InstanceLabelSelector{
				{Key: "host"},
				{Exclude: true, Key: "host"},
				{IncludeAll: true},
			},
		},
		"exclude before explicit": {
			selectors: []program.InstanceLabelSelector{
				{Exclude: true, Key: "host"},
				{Key: "host"},
				{IncludeAll: true},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			plan := compileInstanceLabelPlan(program.ChartIdentity{
				InstanceByLabels: tc.selectors,
			})
			assert.True(t, plan.includeAll)
			assert.Empty(t, plan.explicitKeys)
			assert.Empty(t, plan.explicitSet)
			assert.Contains(t, plan.excludeSet, "host")
		})
	}
}
