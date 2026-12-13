// SPDX-License-Identifier: GPL-3.0-or-later

package chartengine

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

type scratchStepOp int

const (
	scratchCommit scratchStepOp = iota
	// scratchAbort prepares and aborts; the next step plans the same charts again.
	scratchAbort
	// scratchAbandon prepares and drops the attempt; ResetMaterialized releases it.
	scratchAbandon
	// scratchFailBuild prepares with a reader the build rejects after taking its scratch.
	scratchFailBuild
	// scratchPanicScan prepares with a reader that panics partway through the scan.
	scratchPanicScan
	// scratchLoad reloads the engine program directly, then commits a build.
	scratchLoad
)

type scratchStep struct {
	hosts int
	op    scratchStepOp
	// set selects the active template set; -1 keeps the current program.
	set int
}

type scratchOutcome struct {
	Plan  Plan
	Err   string
	Panic bool
}

// TestBuildScratchReuseMatchesFreshBuilds runs one step sequence on an engine that
// reuses its build scratch and on an engine whose scratch is discarded before every
// build, and requires the same outcome for every step. Every plan handed out must
// stay unchanged by the builds that follow it.
func TestBuildScratchReuseMatchesFreshBuilds(t *testing.T) {
	tests := map[string]struct {
		steps []scratchStep
	}{
		"large build then much smaller builds": {
			steps: []scratchStep{
				{hosts: 5},
				{hosts: 700},
				{hosts: 700},
				{hosts: 3},
				{hosts: 3},
				{hosts: 3},
				{hosts: 700},
				{hosts: 40},
				{hosts: 40},
			},
		},
		"failed and panicked builds": {
			steps: []scratchStep{
				{hosts: 30},
				{hosts: 30},
				{hosts: 60, op: scratchFailBuild},
				{hosts: 60},
				{hosts: 20, op: scratchPanicScan},
				{hosts: 20},
				{hosts: 80, op: scratchPanicScan},
				{hosts: 5},
				{hosts: 5},
			},
		},
		"aborted and abandoned attempts": {
			steps: []scratchStep{
				{hosts: 30},
				{hosts: 50, op: scratchAbort},
				{hosts: 50},
				{hosts: 10, op: scratchAbort},
				{hosts: 60, op: scratchAbandon},
				{hosts: 60},
				{hosts: 60},
				{hosts: 4, op: scratchAbandon},
				{hosts: 4},
			},
		},
		"template set switches and reloads": {
			steps: []scratchStep{
				{hosts: 30},
				{hosts: 30, set: 1},
				{hosts: 30, set: 1, op: scratchAbort},
				{hosts: 30, set: 0},
				{hosts: 60, set: -1, op: scratchLoad},
				{hosts: 60, set: -1},
				{hosts: 10, set: 1},
				{hosts: 10, set: 1},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sets := journalTemplateSets(t)
			reused := newScratchTestEngine(t)
			fresh := newScratchTestEngine(t)
			store := metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(2))
			cc := mustCycleController(t, store)
			meter := store.Write().SnapshotMeter("")
			work := meter.Vec("host", "dev", "zone").Gauge("work")
			depth := meter.Vec("host", "pid").Gauge("depth")
			state := meter.Vec("host").
				StateSet("state", metrix.WithStateSetStates("ok", "bad"), metrix.WithStateSetMode(metrix.ModeEnum))
			extra := meter.Vec("host").Gauge("extra")

			type keptPlan struct {
				step int
				plan Plan
				want Plan
			}
			var kept []keptPlan
			reusedBuilds := 0
			for i, step := range tc.steps {
				cc.BeginCycle()
				for h := range step.hosts {
					host := fmt.Sprintf("h%d", h)
					for d := range 1 + (i+h)%3 {
						work.WithLabelValues(host, fmt.Sprintf("d%d", d), []string{"za", "zb"}[(i+d)%2]).
							Observe(metrix.SampleValue(i*10 + h + d))
					}
					depth.WithLabelValues(host, fmt.Sprint((i+h)%2)).Observe(metrix.SampleValue(h % 7))
					state.WithLabelValues(host).Enable([]string{"ok", "bad"}[(i+h)%2])
					extra.WithLabelValues(host).Observe(metrix.SampleValue(i))
				}
				require.NoError(t, cc.CommitCycleSuccess())
				reader := store.Read(metrix.ReadRaw(), metrix.ReadFlatten())

				if reused.state.scratch != nil && reused.state.scratch.chartsByID != nil {
					reusedBuilds++
				}
				fresh.state.scratch = nil
				want := runScratchStep(t, fresh, sets, reader, step)
				got := runScratchStep(t, reused, sets, reader, step)
				require.Equalf(t, step.op == scratchFailBuild, want.Err != "", "step %d error: %s", i, want.Err)
				require.Equalf(t, step.op == scratchPanicScan, want.Panic, "step %d panic", i)
				require.Equalf(t, want, got, "step %d", i)

				if got.Err == "" && !got.Panic {
					kept = append(kept, keptPlan{step: i, plan: got.Plan, want: clonePlan(got.Plan)})
				}
				for _, k := range kept {
					require.Equalf(t, k.want, k.plan, "plan of step %d changed by step %d", k.step, i)
				}
			}
			assert.GreaterOrEqual(t, reusedBuilds, len(tc.steps)/2, "builds that reused scratch")
		})
	}
}

func TestChartOrderAfterSameSizeReplacement(t *testing.T) {
	engine, err := New(WithRuntimeStore(nil))
	require.NoError(t, err)
	store := metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(1))
	set := testTemplateSet(t, nativeEntry("first", "z", "a"), nativeEntry("second", "m", "b"), nativeEntry("third", "zz", "c"))
	for i, metrics := range []map[string]float64{
		{"a": 1, "b": 2}, {"a": 3, "b": 4}, {"a": 5, "b": 6}, {"b": 7, "c": 8}, {"b": 9, "c": 10},
	} {
		attempt := templateAttempt(t, engine, store, set, metrics)
		var ids []string
		for _, action := range attempt.Plan().Actions {
			if update, ok := action.(UpdateChartAction); ok {
				ids = append(ids, update.ChartID)
			}
		}
		require.Len(t, ids, 2)
		if i < 3 {
			assert.Equal(t, []string{"m", "z"}, ids)
		} else {
			assert.Equal(t, []string{"m", "zz"}, ids)
		}
		require.NoError(t, attempt.Commit())
	}
}

func TestBuildScratchReleasesOversizedStorage(t *testing.T) {
	const template = `
version: v1
groups:
  - family: Work
    metrics: [work, lat_bucket]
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
          - selector: lat_bucket
`
	const large = 4 * scratchShrinkMinPeak

	for _, tc := range []struct {
		name         string
		failedBuilds bool
	}{
		{name: "successful builds with quiet materialized charts"},
		{
			name:         "repeated scan errors after a large build",
			failedBuilds: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := newContextLimitEngine(t, 0, template)
			store := metrix.NewCollectorStore()
			plan, err := buildPlan(engine, contextLimitCycle(t, store, large, 0, 1))
			require.NoError(t, err)
			require.Len(t, contextLimitUpdates(plan), large)

			if tc.failedBuilds {
				cc := mustCycleController(t, store)
				invalid := store.Write().SnapshotMeter("").Vec("client").Gauge("lat_bucket")
				reject := func() {
					t.Helper()
					cc.BeginCycle()
					invalid.WithLabelValues("invalid").Observe(1)
					require.NoError(t, cc.CommitCycleSuccess())
					_, err := engine.PreparePlan(store.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
					require.ErrorContains(t, err, "cannot infer dimension label key from non-flattened series metadata")
				}
				reject()
				require.Nil(t, engine.state.scratch.chartsByID)
				reject()
				assert.NotNil(t, engine.state.scratch.chartsByID, "another rejected build keeps its small map")
				assert.Zero(t, cap(engine.state.scratch.chartStates))
			}

			plan, err = buildPlan(engine, contextLimitCycle(t, store, 1, 0, 1))
			require.NoError(t, err)
			require.Len(t, contextLimitUpdates(plan), 1)
			if tc.failedBuilds {
				assert.NotNil(t, engine.state.scratch.chartsByID, "recovery keeps its small map")
			} else {
				assert.Nil(t, engine.state.scratch.chartsByID, "the first small build drops oversized scratch")
			}
			assert.Zero(t, cap(engine.state.scratch.chartStates))

			plan, err = buildPlan(engine, contextLimitCycle(t, store, 1, 0, 1))
			require.NoError(t, err)
			require.Len(t, contextLimitUpdates(plan), 1)
			require.Len(t, engine.state.materialized.charts, large, "quiet charts still exist")
			assert.NotNil(t, engine.state.scratch.chartsByID, "the small build keeps its scratch")
			assert.Equal(t, 1, engine.state.scratch.peakCharts)
			assert.Equal(t, 1, cap(engine.state.scratch.chartStates))
		})
	}

	t.Run("context pruning hides candidate map growth", func(t *testing.T) {
		engine := newContextLimitEngine(t, 1, template)
		store := metrix.NewCollectorStore()
		plan, err := buildPlan(engine, contextLimitCycle(t, store, large, 0, 1))
		require.NoError(t, err)
		require.Empty(t, contextLimitUpdates(plan), "all candidates exceeded the shared context limit")
		require.NotNil(t, engine.state.scratch.chartsByID)
		assert.Equal(t, large, engine.state.scratch.peakCharts)

		plan, err = buildPlan(engine, contextLimitCycle(t, store, 1, 0, 1))
		require.NoError(t, err)
		require.Len(t, contextLimitUpdates(plan), 1)
		assert.Nil(t, engine.state.scratch.chartsByID, "the small build drops the map grown before pruning")
	})
}

func newScratchTestEngine(t *testing.T) *Engine {
	t.Helper()
	engine, err := New(WithRuntimeStore(nil))
	require.NoError(t, err)
	return engine
}

func runScratchStep(t *testing.T, engine *Engine, sets [2]*TemplateSet, reader metrix.Reader, step scratchStep) (out scratchOutcome) {
	t.Helper()
	opts := PlanOptions{}
	if step.set >= 0 {
		opts.TemplateSet = sets[step.set]
	}
	switch step.op {
	case scratchFailBuild:
		// The template set includes inferred dimensions, which need flattened reader metadata.
		reader = unflattenedReader{Reader: reader}
	case scratchPanicScan:
		reader = panickingScanReader{Reader: reader, panicAfter: step.hosts}
	case scratchLoad:
		spec, err := charttpl.DecodeYAML([]byte(journalCoreYAML))
		require.NoError(t, err)
		spec.ContextNamespace = "jr"
		require.NoError(t, engine.Load(spec, 2))
	}

	defer func() {
		if r := recover(); r != nil {
			out = scratchOutcome{Panic: true}
		}
	}()
	attempt, err := engine.PreparePlanWithOptions(reader, opts)
	if err != nil {
		return scratchOutcome{Err: err.Error()}
	}
	plan := attempt.Plan()
	switch step.op {
	case scratchAbort:
		attempt.Abort()
	case scratchAbandon:
		engine.ResetMaterialized()
	default:
		require.NoError(t, attempt.Commit())
	}
	return scratchOutcome{Plan: plan}
}

// clonePlan deep-copies every slice and map a plan holds.
func clonePlan(plan Plan) Plan {
	out := Plan{
		Actions:            make([]EngineAction, 0, len(plan.Actions)),
		InferredDimensions: slices.Clone(plan.InferredDimensions),
	}
	for _, action := range plan.Actions {
		switch v := action.(type) {
		case CreateChartAction:
			v.Labels = maps.Clone(v.Labels)
			v.Variables = slices.Clone(v.Variables)
			action = v
		case UpdateChartLabelsAction:
			v.Labels = maps.Clone(v.Labels)
			action = v
		case UpdateChartAction:
			v.Values = slices.Clone(v.Values)
			v.Variables = slices.Clone(v.Variables)
			action = v
		}
		out.Actions = append(out.Actions, action)
	}
	return out
}

// unflattenedReader hides the flattened-read marker of the reader it wraps.
type unflattenedReader struct {
	metrix.Reader
}

// panickingScanReader panics after visiting panicAfter series.
type panickingScanReader struct {
	metrix.Reader
	panicAfter int
}

func (r panickingScanReader) FlattenedRead() bool { return true }

func (r panickingScanReader) ForEachSeriesIdentityRaw(
	fn func(identity metrix.SeriesIdentity, meta metrix.SeriesMeta, name string, labels []metrix.Label, v metrix.SampleValue),
) {
	visited := 0
	r.Reader.(metrix.SeriesIdentityRawIterator).ForEachSeriesIdentityRaw(
		func(identity metrix.SeriesIdentity, meta metrix.SeriesMeta, name string, labels []metrix.Label, v metrix.SampleValue) {
			if visited == r.panicAfter {
				panic("test: scan")
			}
			visited++
			fn(identity, meta, name, labels, v)
		},
	)
}

func TestBuildScratchRelease(t *testing.T) {
	type kept struct {
		Charts     bool
		PeakCharts int
	}
	tests := map[string]struct {
		peak   int
		charts int
		want   kept
	}{
		"small scratch is kept": {
			peak:   scratchShrinkMinPeak - 1,
			charts: 1,
			want:   kept{Charts: true, PeakCharts: scratchShrinkMinPeak - 1},
		},
		"large scratch used to a quarter is kept": {
			peak:   4 * scratchShrinkMinPeak,
			charts: scratchShrinkMinPeak,
			want:   kept{Charts: true, PeakCharts: 4 * scratchShrinkMinPeak},
		},
		"large scratch used under a quarter is dropped": {
			peak:   4 * scratchShrinkMinPeak,
			charts: scratchShrinkMinPeak - 1,
			want:   kept{Charts: false, PeakCharts: 0},
		},
		"a build over the peak raises it": {
			peak:   10,
			charts: 20,
			want:   kept{Charts: true, PeakCharts: 20},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			scratch := &buildScratch{peakCharts: tc.peak}
			chartsByID := make(map[string]*chartState, tc.charts)
			chartStates := make([]chartState, tc.charts, tc.charts+1)
			chartIDs := make([]string, 0, tc.charts)
			for i := range chartStates {
				id := fmt.Sprint(i)
				chartStates[i] = chartState{chartID: id, observedCount: 1}
				chartsByID[id] = &chartStates[i]
				chartIDs = append(chartIDs, id)
			}

			scratch.releaseCharts(chartsByID, chartStates, chartIDs, tc.charts)
			assert.Equal(t, tc.want, kept{Charts: scratch.chartsByID != nil, PeakCharts: scratch.peakCharts})

			gotMap, gotStates, gotIDs, _ := scratch.takeCharts()
			assert.Nil(t, scratch.chartsByID, "take moves the scratch out")
			if !tc.want.Charts {
				assert.Nil(t, gotMap)
				assert.Nil(t, gotStates)
				assert.Nil(t, gotIDs)
				return
			}
			assert.Empty(t, gotMap)
			assert.Empty(t, gotStates)
			assert.Empty(t, gotIDs)
			// Released storage holds no reference left by the build.
			assert.Equal(t, make([]chartState, cap(gotStates)), gotStates[:cap(gotStates)])
			assert.Equal(t, make([]string, cap(gotIDs)), gotIDs[:cap(gotIDs)])
		})
	}
}

func TestBuildScratchJournalRecords(t *testing.T) {
	type taken struct {
		EntriesCap int
		SeqsCap    int
	}
	tests := map[string]struct {
		used     int
		capacity int
		sizing   journalSizing
		want     taken
	}{
		"records sized for the next journal are reused": {
			used:     10,
			capacity: 16,
			sizing:   journalSizing{entries: 12, seqs: 12},
			want:     taken{EntriesCap: 16, SeqsCap: 16},
		},
		"records smaller than the next journal needs are replaced": {
			used:     10,
			capacity: 16,
			sizing:   journalSizing{entries: 20, seqs: 30},
			want:     taken{EntriesCap: 20, SeqsCap: 30},
		},
		"large records used under a quarter are dropped": {
			used:     scratchShrinkMinPeak - 1,
			capacity: 4 * scratchShrinkMinPeak,
			sizing:   journalSizing{entries: 5, seqs: 6},
			want:     taken{EntriesCap: 5, SeqsCap: 6},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			scratch := &buildScratch{}
			first := newScratchPlanJournal(1, journalSizing{}, scratch)
			dim := &dimBuildEntry{}
			first.entries = make([]entryUndo, tc.used, tc.capacity)
			first.seqs = make([]seqUndo, tc.used, tc.capacity)
			for i := range tc.used {
				first.entries[i] = entryUndo{entry: dim}
				first.seqs[i] = seqUndo{seq: &dim.seenSeq}
			}
			first.rollback()
			assert.Nil(t, first.entries)
			assert.Nil(t, first.scratch)

			next := newScratchPlanJournal(2, tc.sizing, scratch)
			assert.Equal(t, tc.want, taken{EntriesCap: cap(next.entries), SeqsCap: cap(next.seqs)})
			assert.Empty(t, next.entries)
			assert.Empty(t, next.seqs)
			assert.Equal(t, make([]entryUndo, cap(next.entries)), next.entries[:cap(next.entries)])
			assert.Equal(t, make([]seqUndo, cap(next.seqs)), next.seqs[:cap(next.seqs)])
			assert.Nil(t, scratch.journalEntries, "take moves the records out")
		})
	}
}
