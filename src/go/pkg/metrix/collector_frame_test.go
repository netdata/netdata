// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readValues returns every scalar series visible to r as "name{k=v,...}" => value.
func readValues(r Reader) map[string]SampleValue {
	out := make(map[string]SampleValue)
	r.ForEachSeries(func(name string, labels LabelView, v SampleValue) {
		var pairs []string
		labels.Range(func(key, value string) bool {
			pairs = append(pairs, key+"="+value)
			return true
		})
		slices.Sort(pairs)
		out[name+"{"+strings.Join(pairs, ",")+"}"] = v
	})
	return out
}

func TestStagedSlab(t *testing.T) {
	var slab stagedSlab[stagedGauge]

	const n = 1000
	entries := make([]*stagedGauge, n)
	for i := range entries {
		entries[i] = slab.next()
		require.Equal(t, stagedGauge{}, *entries[i], "entry %d is not zeroed", i)
		entries[i].value = SampleValue(i)
		entries[i].name = "m"
	}
	// Chunks are never reallocated, so every entry keeps its address and value.
	for i, e := range entries {
		require.Equal(t, SampleValue(i), e.value, "entry %d moved or was overwritten", i)
	}
	chunkSizes := make([]int, 0, len(slab.chunks))
	for _, c := range slab.chunks {
		chunkSizes = append(chunkSizes, len(c))
	}
	assert.Equal(t, []int{16, 32, 64, 128, 256, 256, 256}, chunkSizes)
	assert.Equal(t, n, slab.len())

	slab.reset()
	assert.Equal(t, 0, slab.len())
	for i, e := range entries {
		require.Equal(t, stagedGauge{}, *e, "entry %d still references staged data after reset", i)
	}

	// The next cycle reuses the same chunks from the start.
	chunks := len(slab.chunks)
	assert.Same(t, entries[0], slab.next())
	for range n - 1 {
		slab.next()
	}
	assert.Equal(t, chunks, len(slab.chunks), "a cycle of the same size must not grow the slab")
}

// TestCycleFrameRecycle checks, through the frame internals (the only place the property is
// visible), that an ended cycle leaves its frame empty for reuse: every field is cleared or
// zero, staged maps keep their storage, and the next BeginCycle reuses the frame.
func TestCycleFrameRecycle(t *testing.T) {
	tests := map[string]struct {
		end     func(t *testing.T, cc CycleController)
		failErr bool
	}{
		"commit success": {
			end: func(t *testing.T, cc CycleController) { require.NoError(t, cc.CommitCycleSuccess()) },
		},
		"abort": {
			end: func(_ *testing.T, cc CycleController) { cc.AbortCycle() },
		},
		"failed commit": {
			end: func(t *testing.T, cc CycleController) {
				require.ErrorIs(t, cc.CommitCycleSuccess(), ErrHostScopeConflict)
			},
			failErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			s := NewCollectorStore()
			sv := collectorStoreViewForTest(t, s)
			cc := cycleController(t, s)
			sm := s.Write().SnapshotMeter("svc")
			stm := s.Write().StatefulMeter("svc")
			scope := HostScope{ScopeKey: "vm/a", GUID: "guid-a", Hostname: "a", Labels: map[string]string{"k": "v"}}

			cc.BeginCycle()
			frame := sv.core.active
			sm.Gauge("g").Observe(1)
			stm.Gauge("sg").Add(2)
			sm.Counter("c").ObserveTotal(3)
			stm.Counter("sc").Add(4)
			sm.WithHostScope(scope).Gauge("scoped").Observe(5)
			sm.Histogram("h").ObservePoint(HistogramPoint{Count: 1, Sum: 1, Buckets: []BucketPoint{{UpperBound: 1, CumulativeCount: 1}}})
			sm.Summary("s").ObservePoint(SummaryPoint{Count: 1, Sum: 1})
			sm.StateSet("st", WithStateSetStates("a", "b")).ObserveStateSet(StateSetPoint{States: map[string]bool{"a": true}})
			sm.MeasureSetGauge("msg", WithMeasureSetFields(MeasureFieldSpec{Name: "v"})).ObservePoint(MeasureSetPoint{Values: []SampleValue{6}})
			sm.MeasureSetCounter("msc", WithMeasureSetFields(MeasureFieldSpec{Name: "v"})).ObserveTotalPoint(MeasureSetPoint{Values: []SampleValue{7}})
			// An incompatible same-key write records a conflict (the name is dropped at commit).
			sm.Gauge("dup").Observe(8)
			stm.Gauge("dup").Set(9)
			if tc.failErr {
				sm.WithHostScope(HostScope{ScopeKey: "vm/a", GUID: "guid-a", Hostname: "renamed"}).Gauge("scoped").Observe(10)
			}
			require.NotEmpty(t, frame.pendingInstruments)
			require.NotEmpty(t, frame.conflicts)
			require.Equal(t, tc.failErr, frame.err != nil)

			tc.end(t, cc)

			require.Nil(t, sv.core.active)
			require.Same(t, frame, sv.core.spareFrame, "a small frame is kept for the next cycle")
			assertFrameEmpty(t, frame)
			assert.NotNil(t, frame.gauges, "staged maps keep their storage")
			assert.NotNil(t, frame.counters, "staged maps keep their storage")

			cc.BeginCycle()
			assert.Same(t, frame, sv.core.active, "BeginCycle reuses the spare frame")
			assert.Equal(t, sv.core.sequence, frame.seq)
			assert.Nil(t, sv.core.spareFrame)
			cc.AbortCycle()
		})
	}
}

// assertFrameEmpty checks every cycleFrame field, so a field added without recycle support fails.
func assertFrameEmpty(t *testing.T, frame *cycleFrame) {
	t.Helper()
	v := reflect.ValueOf(frame).Elem()
	for i := range v.NumField() {
		field, name := v.Field(i), v.Type().Field(i).Name
		switch {
		case name == "peakStaged":
			// Carried across cycles by design.
		case name == "gaugeSlab":
			assertSlabEmpty(t, &frame.gaugeSlab)
		case name == "counterSlab":
			assertSlabEmpty(t, &frame.counterSlab)
		case field.Kind() == reflect.Map:
			assert.Zero(t, field.Len(), "frame field %s is not empty", name)
		default:
			assert.True(t, field.IsZero(), "frame field %s is not zero", name)
		}
	}
}

func assertSlabEmpty[T any](t *testing.T, slab *stagedSlab[T]) {
	t.Helper()
	var zero T
	assert.Zero(t, slab.len())
	for _, chunk := range slab.chunks {
		for i := range chunk {
			require.Equal(t, zero, chunk[i], "slab entry still references staged data")
		}
	}
}

// TestCycleFrameShrink pins when a recycled frame is dropped (internal: only the spare
// frame shows it). Sizes are staged scalar writes per cycle.
func TestCycleFrameShrink(t *testing.T) {
	tests := map[string]struct {
		cycles   []int
		wantKept bool
	}{
		"steady small cycles keep the frame":     {cycles: []int{50, 50, 50}, wantKept: true},
		"small peak is never dropped":            {cycles: []int{1000, 1}, wantKept: true},
		"burst then a quarter of it keeps":       {cycles: []int{4000, 1000}, wantKept: true},
		"burst then much smaller drops":          {cycles: []int{4000, 999}, wantKept: false},
		"burst then empty drops":                 {cycles: []int{2000, 0}, wantKept: false},
		"new frame after a drop starts its peak": {cycles: []int{4000, 10, 10}, wantKept: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			s := NewCollectorStore()
			sv := collectorStoreViewForTest(t, s)
			cc := cycleController(t, s)
			vec := s.Write().SnapshotMeter("svc").Vec("id").Gauge("g")

			var last *cycleFrame
			for _, n := range tc.cycles {
				cc.BeginCycle()
				last = sv.core.active
				for i := range n {
					vec.WithLabelValues(fmt.Sprint(i)).Observe(SampleValue(i))
				}
				require.NoError(t, cc.CommitCycleSuccess())
			}
			if tc.wantKept {
				assert.Same(t, last, sv.core.spareFrame)
			} else {
				assert.Nil(t, sv.core.spareFrame)
			}
			// Dropping a frame never changes what was committed.
			assert.Len(t, readValues(s.Read()), tc.cycles[len(tc.cycles)-1])
		})
	}
}

func TestCycleFrameShrinkAfterDroppedStructuredBurst(t *testing.T) {
	s := NewCollectorStore()
	sv := collectorStoreViewForTest(t, s)
	cc := cycleController(t, s)
	meter := s.Write().SnapshotMeter("svc")
	histogram := meter.Vec("id").Histogram("ambiguous")
	gauge := meter.Gauge("ok")

	cc.BeginCycle()
	burst := sv.core.active
	for i := range 4096 {
		histogram.WithLabelValues(fmt.Sprint(i)).ObservePoint(HistogramPoint{
			Count:   1,
			Sum:     1,
			Buckets: []BucketPoint{{UpperBound: SampleValue(1 + i%2), CumulativeCount: 1}},
		})
	}
	gauge.Observe(7)
	require.NoError(t, cc.CommitCycleSuccess())
	require.Same(t, burst, sv.core.spareFrame)
	reader := s.Read(ReadFlatten(), ReadRaw())
	require.Equal(t, uint64(1), reader.CollectMeta().DroppedNames)
	require.Equal(t, map[string]SampleValue{"svc.ok{}": 7}, readValues(reader))

	cc.BeginCycle()
	require.Same(t, burst, sv.core.active)
	gauge.Observe(8)
	require.NoError(t, cc.CommitCycleSuccess())
	require.Equal(t, map[string]SampleValue{"svc.ok{}": 8}, readValues(s.Read(ReadFlatten(), ReadRaw())))
	require.Nil(t, sv.core.spareFrame, "the dropped writes still grew the burst frame")
}

// TestCycleFrameReuseSemantics checks through the reader that nothing staged in one cycle
// leaks into the next one through the reused frame.
func TestCycleFrameReuseSemantics(t *testing.T) {
	s := NewCollectorStore()
	cc := cycleController(t, s)
	sm := s.Write().SnapshotMeter("svc")
	stm := s.Write().StatefulMeter("svc")
	ga, gb := sm.Gauge("a"), sm.Gauge("b")
	ca := sm.Counter("ca")
	sg := stm.Gauge("sg")
	sc := stm.Counter("sc")

	type cycle struct {
		write func()
		abort bool
		want  map[string]SampleValue
	}
	cycles := []cycle{
		{
			write: func() { ga.Observe(1); gb.Observe(2); ca.ObserveTotal(10); sg.Add(5); sc.Add(1) },
			want:  map[string]SampleValue{"svc.a{}": 1, "svc.b{}": 2, "svc.ca{}": 10, "svc.sg{}": 5, "svc.sc{}": 1},
		},
		{
			write: func() { ga.Observe(3); ca.ObserveTotal(15); sg.Add(1) },
			want:  map[string]SampleValue{"svc.a{}": 3, "svc.ca{}": 15, "svc.sg{}": 6, "svc.sc{}": 1},
		},
		{
			write: func() { ga.Observe(100); gb.Observe(100); ca.ObserveTotal(100); sg.Add(100); sc.Add(100) },
			abort: true,
			// A failed attempt hides snapshot series; stateful ones stay visible.
			want: map[string]SampleValue{"svc.sg{}": 6, "svc.sc{}": 1},
		},
		{
			write: func() { gb.Observe(4); ca.ObserveTotal(18); sg.Add(1); sc.Add(2) },
			want:  map[string]SampleValue{"svc.b{}": 4, "svc.ca{}": 18, "svc.sg{}": 7, "svc.sc{}": 3},
		},
	}

	for i, c := range cycles {
		cc.BeginCycle()
		c.write()
		if c.abort {
			cc.AbortCycle()
		} else {
			require.NoError(t, cc.CommitCycleSuccess())
		}
		assert.Equal(t, c.want, readValues(s.Read()), "cycle %d", i)
	}

	cc.BeginCycle()
	ca.ObserveTotal(20)
	require.NoError(t, cc.CommitCycleSuccess())
	mustDelta(t, s.Read(), "svc.ca", nil, 2)
}
