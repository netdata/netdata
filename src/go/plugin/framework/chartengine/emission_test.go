// SPDX-License-Identifier: GPL-3.0-or-later

package chartengine

import (
	"errors"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/stretchr/testify/require"
)

const emissionTemplate = `
version: v1
groups:
  - family: Work
    metrics: [work]
    charts:
      - id: worker
        title: Worker
        context: work.worker
        units: tasks
        instances: {by_labels: [client]}
        lifecycle: {expire_after_cycles: 0}
        dimensions:
          - selector: work
            name: tasks
`

func TestEmissionBufferOwnership(t *testing.T) {
	engine := newContextLimitEngine(t, 0, emissionTemplate)
	reference := newContextLimitEngine(t, 0, emissionTemplate)
	store := metrix.NewCollectorStore()
	var buffer updateBuffer

	// Hold both an aborted and a committed public plan across buffered cycles.
	var retained, snapshots []Plan
	for i := range 2 {
		reader := contextLimitCycle(t, store, 2, 0, float64(i))
		a, err := engine.PreparePlan(reader)
		require.NoError(t, err)
		r, err := reference.PreparePlan(reader)
		require.NoError(t, err)
		retained = append(retained, a.Plan())
		snapshots = append(snapshots, clonePlan(r.Plan()))
		if i == 0 {
			a.Abort()
			r.Abort()
		} else {
			require.NoError(t, a.Commit())
			require.NoError(t, r.Commit())
		}
	}

	var firstSlot *bufferedUpdate
	var warmValues *UpdateDimensionValue
	const peak = scratchShrinkMinPeak + 1
	for i, count := range []int{peak, peak, 3} {
		reader := contextLimitCycle(t, store, count, 0, float64(10+i))
		r, err := reference.PreparePlan(reader)
		require.NoError(t, err)
		var lifecycle []EngineAction
		emission, err := engine.PrepareEmission(reader, PlanOptions{}, &buffer, func(actions []EngineAction) error {
			want := r.Plan().Actions
			require.Len(t, actions, len(want))
			for j, action := range actions {
				if update, ok := want[j].(UpdateChartAction); ok {
					require.Equal(t, update, action.(*bufferedUpdate).Action)
				} else {
					require.Equal(t, want[j], action)
					lifecycle = append(lifecycle, action)
				}
			}
			require.Len(t, buffer, count)
			if i == 2 {
				require.Same(t, warmValues, &buffer[0].Action.Values[0])
			}
			if i == 0 {
				firstSlot = &buffer[0]
			} else {
				require.Same(t, firstSlot, &buffer[0])
			}
			return nil
		})
		require.NoError(t, err)
		require.True(t, emission.HasActions)
		require.Equal(t, lifecycle, emission.LifecycleActions)
		require.Empty(t, buffer)
		if i == 2 {
			require.Zero(t, cap(buffer))
			require.Zero(t, cap(engine.state.scratch.values))
		} else {
			values := engine.state.scratch.values
			require.Empty(t, values)
			require.GreaterOrEqual(t, cap(values), count)
			for _, value := range values[:cap(values)] {
				require.Zero(t, value)
			}
			warmValues = &values[:cap(values)][0]
			for _, slot := range buffer[:cap(buffer)] {
				require.Zero(t, slot)
			}
		}
		if i == 1 {
			emission.Abort()
			r.Abort()
		} else {
			require.NoError(t, emission.Commit())
			require.NoError(t, r.Commit())
		}
		require.Equal(t, snapshots, retained)
	}
}

func TestEmissionValuesRemainExclusiveDuringReset(t *testing.T) {
	engine := newContextLimitEngine(t, 0, emissionTemplate)
	store := metrix.NewCollectorStore()
	var outer, inner updateBuffer
	reader := contextLimitCycle(t, store, 1, 0, 7)
	stale, err := engine.PrepareEmission(reader, PlanOptions{}, &outer, func([]EngineAction) error {
		require.Len(t, outer, 1)
		engine.ResetMaterialized()
		next, err := engine.PrepareEmission(contextLimitCycle(t, store, 1, 0, 9), PlanOptions{}, &inner, func([]EngineAction) error {
			require.Len(t, inner, 1)
			require.Equal(t, float64(9), inner[0].Action.Values[0].Float64)
			require.Equal(t, float64(7), outer[0].Action.Values[0].Float64)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, next.Commit())
		require.Equal(t, float64(7), outer[0].Action.Values[0].Float64)
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, stale.Commit(), ErrStalePlanAttempt)
}

func TestEmissionReusesValuesAfterScanError(t *testing.T) {
	engine := newContextLimitEngine(t, 0, journalCoreYAML)
	store := metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(1))
	cc := mustCycleController(t, store)
	meter := store.Write().SnapshotMeter("")
	depth := meter.WithLabels(metrix.Label{Key: "host", Value: "a"}).Gauge("depth")
	bucket := meter.Gauge("lat_bucket")
	var buffer updateBuffer

	emitDepth := func(value float64) *UpdateDimensionValue {
		t.Helper()
		cc.BeginCycle()
		depth.Observe(value)
		require.NoError(t, cc.CommitCycleSuccess())
		attempt, err := engine.PrepareEmission(store.Read(metrix.ReadRaw(), metrix.ReadFlatten()), PlanOptions{}, &buffer, func([]EngineAction) error {
			require.Len(t, buffer, 1)
			require.Len(t, buffer[0].Action.Values, 1)
			require.Equal(t, value, buffer[0].Action.Values[0].Float64)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, attempt.Commit())
		values := engine.state.scratch.values
		require.Positive(t, cap(values))
		return &values[:1][0]
	}

	warm := emitDepth(1)
	// The template infers bucket names, but this scalar has no histogram metadata.
	cc.BeginCycle()
	bucket.Observe(2)
	require.NoError(t, cc.CommitCycleSuccess())
	_, err := engine.PrepareEmission(store.Read(metrix.ReadRaw(), metrix.ReadFlatten()), PlanOptions{}, &buffer, func([]EngineAction) error {
		t.Fatal("a rejected scan must not emit")
		return nil
	})
	require.ErrorContains(t, err, "cannot infer dimension label key")
	require.Empty(t, buffer)
	require.Same(t, warm, emitDepth(3))
}

func TestEmissionBufferFailureAndRetry(t *testing.T) {
	engine := newContextLimitEngine(t, 0, emissionTemplate)
	store := metrix.NewCollectorStore()
	var buffer updateBuffer
	failure := errors.New("output rejected")
	fresh := func() metrix.Reader { return contextLimitCycle(t, store, 5, 0, 1) }

	_, err := engine.PrepareEmission(fresh(), PlanOptions{}, &buffer, func([]EngineAction) error { return failure })
	require.ErrorIs(t, err, failure)
	require.Empty(t, buffer)
	for _, slot := range buffer[:cap(buffer)] {
		require.Zero(t, slot)
	}
	require.PanicsWithValue(t, failure, func() {
		_, _ = engine.PrepareEmission(fresh(), PlanOptions{}, &buffer, func([]EngineAction) error { panic(failure) })
	})
	require.Empty(t, buffer)
	for _, slot := range buffer[:cap(buffer)] {
		require.Zero(t, slot)
	}

	// Reset invalidates the first transaction while its cleanup actions are
	// pending. The next prepare can reuse the slots before either handle finishes.
	emit := func([]EngineAction) error { return nil }
	stale, err := engine.PrepareEmission(fresh(), PlanOptions{}, &buffer, emit)
	require.NoError(t, err)
	require.NotEmpty(t, stale.LifecycleActions)
	snapshot := clonePlan(Plan{Actions: stale.LifecycleActions})
	engine.ResetMaterialized()
	next, err := engine.PrepareEmission(fresh(), PlanOptions{}, &buffer, emit)
	require.NoError(t, err)
	require.ErrorIs(t, stale.Commit(), ErrStalePlanAttempt)
	require.NoError(t, next.Commit())
	require.Equal(t, snapshot.Actions, stale.LifecycleActions)
}

func TestPrepareEmissionRejectsInvalidHandoff(t *testing.T) {
	engine := newContextLimitEngine(t, 0, emissionTemplate)
	reader := contextLimitCycle(t, metrix.NewCollectorStore(), 1, 0, 7)
	var buffer updateBuffer
	unexpected := func([]EngineAction) error { t.Fatal("unexpected emission"); return nil }
	_, err := engine.PrepareEmission(reader, PlanOptions{}, nil, unexpected)
	require.ErrorContains(t, err, "update buffer")
	_, err = engine.PrepareEmission(reader, PlanOptions{}, &buffer, nil)
	require.ErrorContains(t, err, "callback")

	outer, err := engine.PrepareEmission(reader, PlanOptions{}, &buffer, func([]EngineAction) error {
		require.Len(t, buffer, 1)
		_, err := engine.PrepareEmission(reader, PlanOptions{}, &buffer, unexpected)
		require.ErrorContains(t, err, "update buffer")
		require.Len(t, buffer, 1)
		require.Equal(t, float64(7), buffer[0].Action.Values[0].Float64)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, outer.Commit())
}
