// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"bytes"
	"context"
	"strconv"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/hostoutput"
)

func TestRecycleOutputBlock(t *testing.T) {
	type result struct {
		Len    int
		Cap    int
		Reused bool
	}
	tests := map[string]struct {
		len  int
		cap  int
		want result
	}{
		"small empty block is kept": {
			len:  0,
			cap:  outputBlockShrinkMinCap - 1,
			want: result{Len: 0, Cap: outputBlockShrinkMinCap - 1, Reused: true},
		},
		"large block filled to a quarter is kept": {
			len:  outputBlockShrinkMinCap / outputBlockShrinkRatio,
			cap:  outputBlockShrinkMinCap,
			want: result{Len: outputBlockShrinkMinCap / outputBlockShrinkRatio, Cap: outputBlockShrinkMinCap, Reused: true},
		},
		"large block filled under a quarter is replaced by one that fits": {
			len:  outputBlockShrinkMinCap/outputBlockShrinkRatio - 1,
			cap:  outputBlockShrinkMinCap,
			want: result{Len: 0, Cap: outputBlockShrinkMinCap/outputBlockShrinkRatio - 1, Reused: false},
		},
		"large empty block is released": {
			len:  0,
			cap:  4 * outputBlockShrinkMinCap,
			want: result{Len: 0, Cap: 0, Reused: false},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			block := make([]byte, tc.len, tc.cap)
			got := recycleOutputBlock(block)
			assert.Equal(t, tc.want, result{
				Len:    len(got),
				Cap:    cap(got),
				Reused: cap(got) > 0 && unsafe.SliceData(got) == unsafe.SliceData(block),
			})
		})
	}
}

// TestJobV2OutputBlockReuse runs one cycle sequence on a job that reuses its output
// block and on a job that starts every cycle without one, and requires the same
// emitted bytes for every cycle.
func TestJobV2OutputBlockReuse(t *testing.T) {
	scopeA := metrix.HostScope{
		ScopeKey: "scope-a",
		GUID:     "guid-a",
		Hostname: "host-a",
	}
	badScope := metrix.HostScope{
		ScopeKey: "scope-bad",
		GUID:     "guid-bad",
		Hostname: "bad\nhost",
	}

	tests := map[string]struct {
		cycles []outputBlockCycle
	}{
		"large then small then large cycles": {
			cycles: []outputBlockCycle{
				{defaultEntities: 300},
				{defaultEntities: 300},
				{defaultEntities: 2},
				{defaultEntities: 2},
				{defaultEntities: 300},
				{defaultEntities: 300},
				{defaultEntities: 2},
			},
		},
		"two scopes of changing size": {
			cycles: []outputBlockCycle{
				{defaultEntities: 50, scope: &scopeA, scopeEntities: 50},
				{defaultEntities: 50, scope: &scopeA, scopeEntities: 5},
				{defaultEntities: 5, scope: &scopeA, scopeEntities: 50},
				{defaultEntities: 5, scope: &scopeA, scopeEntities: 5},
			},
		},
		"panic after the first scope's output was appended": {
			cycles: []outputBlockCycle{
				{defaultEntities: 100, scope: &scopeA, scopeEntities: 10},
				// Reads: scope work, the default scope, then scope-a.
				{defaultEntities: 100, scope: &scopeA, scopeEntities: 10, panicOnRead: 3},
				{defaultEntities: 100, scope: &scopeA, scopeEntities: 10},
				{defaultEntities: 3, scope: &scopeA, scopeEntities: 3},
			},
		},
		"failed scope after the first scope's output was appended": {
			cycles: []outputBlockCycle{
				{defaultEntities: 100},
				{defaultEntities: 100, scope: &badScope, scopeEntities: 10},
				{defaultEntities: 100},
				{defaultEntities: 3},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			reused := newOutputBlockJob(t, tc.cycles)
			fresh := newOutputBlockJob(t, tc.cycles)

			for i := range tc.cycles {
				sample := netdataapi.NewSampleTime(time.Unix(1700000000+int64(i), 0))
				fresh.job.outputs = nil
				want, _, wantPanicked := fresh.run(t, sample, tc.cycles[i])
				previous := reused.job.outputs
				got, used, gotPanicked := reused.run(t, sample, tc.cycles[i])

				require.Equal(t, tc.cycles[i].panicOnRead > 0, wantPanicked, "cycle %d", i)
				assert.Equal(t, wantPanicked, gotPanicked, "cycle %d", i)
				assert.Equal(t, want, got, "cycle %d", i)
				if gotPanicked {
					continue
				}
				require.NotEmpty(t, got, "cycle %d", i)

				// The next cycle gets this cycle's block, or a new one sized to its use.
				block := reused.job.outputs
				fits := used > 0 && used <= cap(previous)
				shrinks := cap(previous) >= outputBlockShrinkMinCap && used*outputBlockShrinkRatio < cap(previous)
				if fits && !shrinks {
					assert.Same(t, unsafe.SliceData(previous), unsafe.SliceData(block), "cycle %d should reuse its backing array", i)
				}
				assert.True(t, len(block) == used || len(block) == 0 && cap(block) == used,
					"cycle %d used %d bytes, kept len %d cap %d", i, used, len(block), cap(block))
				assert.True(t, cap(block) < outputBlockShrinkMinCap || used*outputBlockShrinkRatio >= cap(block),
					"cycle %d retains %d bytes for %d", i, cap(block), used)
			}
		})
	}
}

func TestJobV2ReleasesOutputBlockBeforeCollectorCleanup(t *testing.T) {
	cycle := outputBlockCycle{defaultEntities: 20}
	fixture := newOutputBlockJob(t, []outputBlockCycle{cycle})
	_, used, panicked := fixture.run(t, netdataapi.NewSampleTime(time.Unix(1700000000, 0)), cycle)
	require.False(t, panicked)
	require.Positive(t, used)
	require.Positive(t, cap(fixture.job.outputs))

	module := fixture.job.module.(*mockModuleV2)
	module.cleanupFunc = func(context.Context) {
		assert.Zero(t, cap(fixture.job.outputs), "collector cleanup no longer needs the cycle block")
	}
	fixture.job.Cleanup()
}

type outputBlockCycle struct {
	defaultEntities int
	scope           *metrix.HostScope
	scopeEntities   int
	// panicOnRead makes the cycle's n-th store read panic.
	panicOnRead int
}

type outputBlockJob struct {
	job   *JobV2
	store *panickingReadStore
	out   *bytes.Buffer
}

func newOutputBlockJob(t *testing.T, cycles []outputBlockCycle) *outputBlockJob {
	t.Helper()
	store := metrix.NewCollectorStore()
	readStore := &panickingReadStore{CollectorStore: store}
	cycle := 0
	module := &mockModuleV2{
		store:    store,
		template: benchmarkV2CycleTemplate(),
		collectFunc: func(context.Context) error {
			c := cycles[cycle]
			cycle++
			meter := store.Write().SnapshotMeter("")
			observeOutputBlockEntities(meter, c.defaultEntities, cycle)
			if c.scope != nil {
				observeOutputBlockEntities(meter.WithHostScope(*c.scope), c.scopeEntities, cycle)
			}
			return nil
		},
	}
	var out bytes.Buffer
	job := NewJobV2(JobV2Config{
		PluginName:  pluginName,
		Name:        jobName,
		ModuleName:  modName,
		FullName:    modName + "_" + jobName,
		Module:      module,
		Out:         &out,
		UpdateEvery: 1,
		Publication: hostoutput.New(),
	})
	job.Mute()
	require.NoError(t, job.AutoDetectionManaged(context.Background()))
	t.Cleanup(job.CleanupRejected)
	job.store = readStore
	return &outputBlockJob{job: job, store: readStore, out: &out}
}

// run performs the emission part of one runOnce with a fixed sample time and returns
// what the cycle wrote, the scope output bytes it prepared and whether it panicked.
func (o *outputBlockJob) run(t *testing.T, sample netdataapi.SampleTime, cycle outputBlockCycle) (string, int, bool) {
	t.Helper()
	o.out.Reset()
	o.store.reads = 0
	o.store.panicOnRead = cycle.panicOnRead
	prepared, ok := o.job.collectAndEmit(sample)
	if o.job.panicked.Load() {
		return o.out.String(), 0, true
	}
	require.True(t, ok)
	used := 0
	for _, scope := range prepared.scopes {
		used += len(scope.output)
	}
	require.NoError(t, o.job.finishPreparedEmission(prepared))
	return o.out.String(), used, false
}

func observeOutputBlockEntities(meter metrix.SnapshotMeter, entities, tick int) {
	for i := range entities {
		entity := newBenchmarkV2CycleEntity(meter, i)
		for k := range entity.counters {
			entity.counters[k].ObserveTotal(metrix.SampleValue(tick * (k + 1)))
		}
		for k := range entity.gauges {
			entity.gauges[k].Observe(metrix.SampleValue(i + k + tick%7 + len(strconv.Itoa(i))))
		}
	}
}

// panickingReadStore panics on one store read of a cycle, after earlier scopes of the
// same cycle have emitted.
type panickingReadStore struct {
	metrix.CollectorStore
	reads       int
	panicOnRead int
}

func (s *panickingReadStore) Read(opts ...metrix.ReadOption) metrix.Reader {
	s.reads++
	if s.panicOnRead > 0 && s.reads == s.panicOnRead {
		panic("test: store read")
	}
	return s.CollectorStore.Read(opts...)
}
