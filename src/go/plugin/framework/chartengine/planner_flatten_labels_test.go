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
		genericReader  bool
	}{
		"automatic promotion":                     {},
		"automatic promotion with generic reader": {genericReader: true},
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
				reader := store.Read(metrix.ReadFlatten())
				if tc.genericReader {
					reader = genericMutableLabelReader{Reader: reader}
				}
				plan, err := buildPlan(engine, reader)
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

// The scalar and the MeasureSet field have the same visible name, labels and
// series ID. Only the field's flatten role makes measure_field ineligible.
func TestBuildPlanFlattenRoleChange(t *testing.T) {
	const template = `version: v1
groups:
  - family: Service
    metrics: [anchor, usage_used]
    charts:
      - id: usage
        title: Usage
        context: usage
        units: bytes
        instances:
          by_labels: %s
%s        dimensions:
          - selector: usage_used
            name: used
          - selector: anchor
            name: anchor
`
	tests := map[string]struct {
		byLabels string
		extra    string
		chartID  string
		anchor   bool
		deferred bool
		identity bool
	}{
		"automatic": {
			byLabels: "[instance]",
			chartID:  "usage_a",
		},
		"explicit with matching prefix": {
			byLabels: "[instance]",
			extra:    "        label_promotion: [measure_field]\n",
			chartID:  "usage_a",
			anchor:   true,
		},
		"deferred admission": {
			byLabels: "[instance]",
			chartID:  "usage_a",
			deferred: true,
		},
		"required identity": {
			byLabels: "[instance, measure_field]",
			chartID:  "usage_a_used",
			identity: true,
		},
		"optional identity": {
			byLabels: "[instance]",
			extra:    "          optional_by_labels: [measure_field]\n",
			chartID:  "usage_a_measure_field_used",
			identity: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			opts := []Option{WithRuntimeStore(nil)}
			if tc.deferred {
				limit := 100
				opts = append(opts, WithEnginePolicy(EnginePolicy{MaxOutputSeriesPerContext: &limit}))
			}
			engine, err := New(opts...)
			require.NoError(t, err)
			require.NoError(t, engine.LoadYAML(fmt.Appendf(nil, template, tc.byLabels, tc.extra), 1))

			store := metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(1))
			cycle := mustCycleController(t, store)
			meter := store.Write().SnapshotMeter("")
			anchor := meter.Gauge("anchor")
			scalar := meter.Gauge("usage_used")
			usage := meter.MeasureSetGauge("usage", metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{Name: "used"}))
			instance := metrix.Label{Key: "instance", Value: "a"}
			labels := meter.LabelSet(instance, metrix.Label{Key: metrix.MeasureSetFieldLabel, Value: "used"})
			plan := func(flat bool, wantScans int) Plan {
				t.Helper()
				cycle.BeginCycle()
				if tc.anchor {
					// Sorted before usage_used, so changing only the latter requires replay.
					anchor.Observe(1, labels)
				}
				if flat {
					usage.ObservePoint(metrix.MeasureSetPoint{Values: []metrix.SampleValue{10}}, meter.LabelSet(instance))
				} else {
					scalar.Observe(9, labels)
				}
				require.NoError(t, cycle.CommitCycleSuccess())
				reader := newCountingMutableLabelReader(t, store.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
				p, err := buildPlan(engine, reader)
				require.NoError(t, err)
				assert.Equal(t, wantScans, reader.iterations)
				return p
			}

			wantLabels := func(flat bool) map[string]string {
				out := map[string]string{"instance": "a"}
				if !flat || tc.identity {
					out[metrix.MeasureSetFieldLabel] = "used"
				}
				return out
			}
			initialScans := 1
			if tc.deferred {
				initialScans = 2
			}
			create := findCreateChartAction(plan(true, initialScans))
			require.NotNil(t, create)
			assert.Equal(t, tc.chartID, create.ChartID)
			assert.Equal(t, wantLabels(true), create.Labels)
			changedScans := 1
			if tc.anchor {
				changedScans = 2
			}
			for _, flat := range []bool{false, true} {
				changed := plan(flat, changedScans)
				if tc.identity {
					assert.Equal(t, []ActionKind{ActionUpdateChart}, actionKinds(changed.Actions))
				} else {
					assert.Equal(t, []ActionKind{ActionUpdateChartLabels, ActionUpdateChart}, actionKinds(changed.Actions))
					update := findUpdateChartLabelsAction(changed)
					if assert.NotNil(t, update) {
						assert.Equal(t, tc.chartID, update.ChartID)
						assert.Equal(t, wantLabels(flat), update.Labels)
					}
				}
				assert.Equal(t, []ActionKind{ActionUpdateChart}, actionKinds(plan(flat, 1).Actions))
			}
		})
	}
}

// Both readers expose status{quantile="0.5",status="ready"}. The label
// naming the dimension and the label eligible for promotion trade places.
func TestBuildPlanInferredDimensionFollowsFlattenRole(t *testing.T) {
	const template = `version: v1
groups:
  - family: Service
    metrics: [status]
    charts:
      - id: service
        title: Service
        context: service
        units: value
        dimensions:
          - selector: status
`
	engine, err := New(WithRuntimeStore(nil))
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(template), 1))
	states := flattenedSnapshotReader(t, func(m metrix.SnapshotMeter) {
		m.StateSet("status", metrix.WithStateSetStates("ready"), metrix.WithStateSetMode(metrix.ModeEnum)).
			ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{"ready": true}},
				m.LabelSet(metrix.Label{Key: "quantile", Value: "0.5"}))
	})
	summary := flattenedSnapshotReader(t, func(m metrix.SnapshotMeter) {
		m.Summary("status", metrix.WithSummaryQuantiles(0.5)).ObservePoint(metrix.SummaryPoint{
			Count:     1,
			Sum:       1,
			Quantiles: []metrix.QuantilePoint{{Quantile: 0.5, Value: 1}},
		}, m.LabelSet(metrix.Label{Key: "status", Value: "ready"}))
	})
	check := func(reader metrix.Reader, dimension string, labels map[string]string) {
		t.Helper()
		attempt, err := engine.PreparePlan(reader)
		require.NoError(t, err)
		defer attempt.Abort() // Keep route discovery, but materialize each chart from scratch.
		assert.Equal(t, dimension, findOnlyCreateDimension(t, attempt.Plan()).Name)
		chart := findCreateChartAction(attempt.Plan())
		require.NotNil(t, chart)
		assert.Equal(t, labels, chart.Labels)
	}
	check(states, "ready", map[string]string{"quantile": "0.5"})
	check(summary, "0.5", map[string]string{"status": "ready"})
	check(states, "ready", map[string]string{"quantile": "0.5"})
}
