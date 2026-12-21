// SPDX-License-Identifier: GPL-3.0-or-later

package chartengine

import (
	"fmt"
	"maps"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each flattened chart below selects one family member by name with a fixed
// dimension name, so neither a selector constraint nor a dimension key label
// excludes the member label that flattening added. The mixed chart adds a
// series that was not flattened and carries the same member label value.
const flattenedMemberLabelsTemplate = `version: v1
groups:
  - family: Service
    metrics: [usage_used, request_seconds, status, latency_seconds_bucket, plain_value, mixed_value]
    chart_defaults:
      instances:
        by_labels: [instance]
%s    charts:
      - id: used
        title: Used
        context: used
        units: bytes
        dimensions:
          - selector: usage_used
            name: used
      - id: p99
        title: P99
        context: p99
        units: seconds
        dimensions:
          - selector: request_seconds
            name: p99
      - id: ready
        title: Ready
        context: ready
        units: state
        dimensions:
          - selector: status
            name: ready
      - id: latency
        title: Latency
        context: latency
        units: observations/s
        dimensions:
          - selector: latency_seconds_bucket
            name: observations
      - id: plain
        title: Plain
        context: plain
        units: value
        dimensions:
          - selector: plain_value
            name: value
      - id: mixed
        title: Mixed
        context: mixed
        units: bytes
        dimensions:
          - selector: usage_used
            name: used
          - selector: mixed_value
            name: other
`

func TestBuildPlanExcludesFlattenedMemberLabelsFromPromotion(t *testing.T) {
	tests := map[string]struct {
		labelPromotion string
		contextLimit   bool
	}{
		"automatic promotion": {},
		"automatic promotion with deferred labels": {
			contextLimit: true,
		},
		"explicit promotion naming member keys": {
			labelPromotion: "      label_promotion: [owner, disk, le, quantile, measure_field, status]\n",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			opts := []Option{WithRuntimeStore(nil)}
			if tc.contextLimit {
				limit := 100
				opts = append(opts, WithEnginePolicy(EnginePolicy{MaxOutputSeriesPerContext: &limit}))
			}
			engine, err := New(opts...)
			require.NoError(t, err)
			require.NoError(t, engine.LoadYAML(fmt.Appendf(nil, flattenedMemberLabelsTemplate, tc.labelPromotion), 1))

			store := metrix.NewCollectorStore()
			cycle := mustCycleController(t, store)
			meter := store.Write().SnapshotMeter("")
			usage := meter.MeasureSetGauge("usage", metrix.WithMeasureSetFields(
				metrix.MeasureFieldSpec{Name: "used"},
				metrix.MeasureFieldSpec{Name: "free"},
			))
			requests := meter.Summary("request_seconds", metrix.WithSummaryQuantiles(0.99))
			status := meter.StateSet("status", metrix.WithStateSetStates("ready"), metrix.WithStateSetMode(metrix.ModeEnum))
			latency := meter.Histogram("latency_seconds", metrix.WithHistogramBounds())
			plain := meter.Gauge("plain_value")
			mixed := meter.Gauge("mixed_value")

			observe := func(disks ...string) {
				cycle.BeginCycle()
				for _, disk := range disks {
					labels := meter.LabelSet(
						metrix.Label{Key: "instance", Value: "a"},
						metrix.Label{Key: "owner", Value: "team"},
						metrix.Label{Key: "disk", Value: disk},
					)
					usage.ObservePoint(metrix.MeasureSetPoint{Values: []metrix.SampleValue{7, 3}}, labels)
					requests.ObservePoint(metrix.SummaryPoint{
						Count:     1,
						Sum:       0.2,
						Quantiles: []metrix.QuantilePoint{{Quantile: 0.99, Value: 0.2}},
					}, labels)
					status.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{"ready": true}}, labels)
					latency.ObservePoint(metrix.HistogramPoint{Count: 1, Sum: 0.2}, labels)
					plain.Observe(1, meter.LabelSet(
						metrix.Label{Key: "instance", Value: "a"},
						metrix.Label{Key: "owner", Value: "team"},
						metrix.Label{Key: "disk", Value: disk},
						metrix.Label{Key: metrix.HistogramBucketLabel, Value: "0.5"},
						metrix.Label{Key: metrix.SummaryQuantileLabel, Value: "0.9"},
						metrix.Label{Key: metrix.MeasureSetFieldLabel, Value: "free"},
						metrix.Label{Key: "status", Value: "stopped"},
					))
					mixed.Observe(1, meter.LabelSet(
						metrix.Label{Key: "instance", Value: "a"},
						metrix.Label{Key: "owner", Value: "team"},
						metrix.Label{Key: "disk", Value: disk},
						metrix.Label{Key: metrix.MeasureSetFieldLabel, Value: "used"},
					))
				}
				require.NoError(t, cycle.CommitCycleSuccess())
			}
			chartLabels := make(map[string]map[string]string)
			plan := func() map[string]map[string]string {
				plan, err := buildPlan(engine, store.Read(metrix.ReadFlatten()))
				require.NoError(t, err)
				for _, action := range plan.Actions {
					switch action := action.(type) {
					case CreateChartAction:
						chartLabels[action.ChartID] = action.Labels
					case UpdateChartLabelsAction:
						chartLabels[action.ChartID] = action.Labels
					}
				}
				return maps.Clone(chartLabels)
			}
			// Member label keys on a series that was not flattened are ordinary labels.
			plainLabels := map[string]string{
				metrix.HistogramBucketLabel: "0.5",
				metrix.SummaryQuantileLabel: "0.9",
				metrix.MeasureSetFieldLabel: "free",
				"status":                    "stopped",
			}
			want := func(common map[string]string) map[string]map[string]string {
				plain := maps.Clone(common)
				maps.Copy(plain, plainLabels)
				return map[string]map[string]string{
					"used_a":    common,
					"p99_a":     common,
					"ready_a":   common,
					"latency_a": common,
					"plain_a":   plain,
					// A member label key is excluded from the whole chart, so the
					// series that was not flattened does not promote it either.
					"mixed_a": common,
				}
			}

			observe("1")
			assert.Equal(t, want(map[string]string{"instance": "a", "owner": "team", "disk": "1"}), plan(),
				"first scan")

			// A second contributor after the first one changes chart membership,
			// so the labels are rebuilt by replaying every contributor.
			observe("1", "2")
			assert.Equal(t, want(map[string]string{"instance": "a", "owner": "team"}), plan(),
				"membership replay")
		})
	}
}
