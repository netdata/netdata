// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"fmt"
	"math"
	"runtime"
	"testing"
	"unsafe"
	"weak"

	"github.com/stretchr/testify/require"
)

// Verify public reads while proving the shared descriptor branch was taken.
// Use enough rows to go beyond the sizing threshold for both metric names.
func TestSharedProjectionReaders(t *testing.T) {
	s := NewCollectorStore()
	cy := cycleController(t, s)
	meter := s.Write().SnapshotMeter("svc").Vec("id")
	gauge := meter.MeasureSetGauge("payload", WithMeasureSetFields(MeasureFieldSpec{Name: "bytes"}, MeasureFieldSpec{Name: "rate", Float: true}))
	remote := gauge.WithHostScope(HostScope{ScopeKey: "remote", GUID: "remote-guid", Hostname: "remote-host"})
	totals := meter.MeasureSetCounter("requests", WithMeasureSetFields(MeasureFieldSpec{Name: "done"}))
	poll := func(seq int) {
		cy.BeginCycle()
		v := []float64{0, 0}
		for i := range 16 {
			key := fmt.Sprint(i)
			v[0], v[1] = float64(seq+i), float64(seq+i)+0.25
			gauge.WithLabelValues(key).ObservePoint(MeasureSetPoint{Values: v})
			v[0] += 100
			remote.WithLabelValues(key).ObservePoint(MeasureSetPoint{Values: v})
			totals.WithLabelValues(key).ObserveTotalFields(map[string]float64{"done": float64(seq * (i + 1))})
			v[0] = -999
		}
		require.NoError(t, cy.CommitCycleSuccess())
	}
	poll(1)
	old := s.Read()
	oldFlat := s.Read(ReadFlatten())
	oldRemote := s.Read(ReadHostScope("remote"), ReadFlatten())
	flat := s.(*storeView).core.snapshot.Load().collectorFlattenedSnapshot()
	desc := func(name, field, id string) *instrumentDescriptor {
		return requireFlattenedSeries(t, flat, "svc."+name+"_"+field, map[string]string{"id": id, MeasureSetFieldLabel: field}).desc
	}
	require.Same(t, desc("payload", "bytes", "0"), desc("payload", "bytes", "15"))
	require.Same(t, desc("requests", "done", "0"), desc("requests", "done", "15"))
	require.NotSame(t, desc("payload", "bytes", "0"), desc("payload", "rate", "0"))
	first := desc("payload", "bytes", "0")
	cy.BeginCycle()
	gauge.WithLabelValues("0").ObserveExpected(nil)
	cy.AbortCycle()
	flat = s.(*storeView).core.snapshot.Load().collectorFlattenedSnapshot()
	require.Same(t, desc("payload", "bytes", "0"), desc("payload", "bytes", "15"))
	poll(2)
	poll(3)
	flat = s.(*storeView).core.snapshot.Load().collectorFlattenedSnapshot()
	require.NotSame(t, first, desc("payload", "bytes", "0"))
	for i := range 16 {
		id := fmt.Sprint(i)
		mustMeasureSet(t, old, "svc.payload", Labels{"id": id}, []float64{float64(1 + i), float64(1+i) + 0.25})
		l := Labels{"id": id, MeasureSetFieldLabel: "bytes"}
		v, ok := oldFlat.Value("svc.payload_bytes", l)
		require.True(t, ok)
		require.Equal(t, float64(1+i), v)
		v, ok = oldRemote.Value("svc.payload_bytes", l)
		require.True(t, ok)
		require.Equal(t, float64(101+i), v)
		v, ok = s.Read(ReadFlatten()).Value("svc.payload_bytes", l)
		require.True(t, ok)
		require.Equal(t, float64(3+i), v)
		mustDelta(t, s.Read(ReadFlatten()), "svc.requests_done", Labels{"id": id, MeasureSetFieldLabel: "done"}, float64(i+1))
	}
}

func TestSharedProjectionNameLifetime(t *testing.T) {
	s := NewCollectorStore()
	cy := cycleController(t, s)
	g := s.Write().SnapshotMeter("svc").Vec("id").MeasureSetGauge("m", WithMeasureSetFields(MeasureFieldSpec{Name: "age"}))
	cy.BeginCycle()
	for i := range 16 {
		g.WithLabelValues(fmt.Sprint(i)).ObserveFields(map[string]float64{"age": float64(i)})
	}
	require.NoError(t, cy.CommitCycleSuccess())
	flat := flattenSnapshot(s.(*storeView).core.snapshot.Load())
	a := requireFlattenedSeries(t, flat, "svc.m_age", map[string]string{"id": "0", MeasureSetFieldLabel: "age"})
	name, id := a.name, a.id
	var others []weak.Pointer[byte]
	for i := 1; i < 16; i++ {
		b := requireFlattenedSeries(t, flat, "svc.m_age", map[string]string{"id": fmt.Sprint(i), MeasureSetFieldLabel: "age"})
		require.Same(t, a.desc, b.desc)
		others = append(others, weak.Make(unsafe.StringData(b.key)))
	}
	a, flat = nil, nil
	runtime.GC()
	runtime.GC()
	for _, ref := range others {
		require.Nil(t, ref.Value())
	}
	runtime.KeepAlive(name)
	runtime.KeepAlive(id)
}

func TestFlatReadTransitions(t *testing.T) {
	s := NewCollectorStore(WithExpireAfterSuccessCycles(1))
	cy := cycleController(t, s)
	meter := s.Write().SnapshotMeter("svc")
	fields := WithMeasureSetFields(MeasureFieldSpec{Name: "age"})
	scope := HostScope{ScopeKey: "key", GUID: "guid", Hostname: "a"}
	poll := func(seq, start int, missing bool) Reader {
		m := meter.WithHostScope(scope)
		g := m.Vec("id").MeasureSetGauge("backup", fields)
		ctr := m.Vec("id").MeasureSetCounter("total", fields)
		cy.BeginCycle()
		for i := start; i < start+16; i++ {
			id := fmt.Sprint(i)
			v := float64(100*seq + i)
			if missing {
				v = math.NaN()
			}
			g.WithLabelValues(id).ObserveFields(map[string]float64{"age": v})
			ctr.WithLabelValues(id).ObserveTotalFields(map[string]float64{"age": float64(seq*4 + i)})
		}
		require.NoError(t, cy.CommitCycleSuccess())
		return s.Read(ReadFlatten(), ReadHostScope(scope.ScopeKey))
	}
	first := poll(1, 0, false)
	gap := poll(2, 0, true)
	recovered := poll(3, 0, false)
	replaced := poll(4, 1, false)
	prior := scope
	scope.Hostname = "b"
	renamed := poll(5, 1, false)
	labels := func(key string) Labels { return Labels{"id": key, MeasureSetFieldLabel: "age"} }
	require.Equal(t, []HostScope{prior}, first.HostScopes())
	require.Equal(t, []HostScope{scope}, renamed.HostScopes())
	for n, r := range []Reader{first, gap, recovered, replaced, renamed} {
		v, ok := r.Value("svc.backup_age", labels("3"))
		require.True(t, ok)
		if n == 1 {
			require.True(t, math.IsNaN(v))
		} else {
			require.Equal(t, float64((n+1)*100+3), v)
		}
		_, hasOld := r.Value("svc.backup_age", labels("0"))
		_, hasNew := r.Value("svc.backup_age", labels("16"))
		require.Equal(t, n < 3, hasOld)
		require.Equal(t, n >= 3, hasNew)
		if n > 0 {
			mustDelta(t, r, "svc.total_age", labels("3"), 4)
		}
		meta, ok := r.SeriesMeta("svc.backup_age", labels("3"))
		require.True(t, ok)
		require.Equal(t, uint64(n+1), meta.LastSeenSuccessSeq)
	}
}

// A current projection may share immutable identity data. It must not
// retain old sample blocks, or any of the row set after replacement.
func TestFlatReadLifetime(t *testing.T) {
	s := NewCollectorStore(WithExpireAfterSuccessCycles(1))
	cy := cycleController(t, s)
	m := s.Write().SnapshotMeter("")
	g := m.Vec("id").MeasureSetGauge("row", WithMeasureSetFields(MeasureFieldSpec{Name: "x"}))
	poll := func(n int, offset int) *readSnapshot {
		cy.BeginCycle()
		for i := range n {
			g.WithLabelValues(fmt.Sprint(i + offset)).ObserveFields(map[string]float64{"x": float64(i)})
		}
		require.NoError(t, cy.CommitCycleSuccess())
		s.Read(ReadFlatten())
		return s.(*storeView).core.snapshot.Load().collectorFlattenedSnapshot()
	}
	first := poll(1000, 0)
	child := requireFlattenedSeries(t, first, "row_x", Labels{"id": "11", MeasureSetFieldLabel: "x"})
	sample := weak.Make(child)
	id := weak.Make(child.seriesIdentity)
	second := poll(1000, 0)
	runtime.KeepAlive(first)
	first, child = nil, nil
	runtime.GC()
	runtime.GC()
	require.Nil(t, sample.Value(), "new projection kept the old sample block")
	third := poll(16, 2000)
	runtime.KeepAlive(second)
	second = nil
	runtime.GC()
	runtime.GC()
	require.Nil(t, id.Value(), "shrunk projection pinned the original identity block")
	runtime.KeepAlive(third)
	runtime.KeepAlive(s)
}

// Pin the previous projection for a guaranteed hit. Record metadata changes
// through the public writer and verify the corresponding reader as well.
func TestFlatReadReuseAndInvalidation(t *testing.T) {
	s := NewCollectorStore(WithExpireAfterSuccessCycles(1))
	cy := cycleController(t, s)
	meter := s.Write().SnapshotMeter("svc")
	fields := WithMeasureSetFields(MeasureFieldSpec{Name: "age"})
	scope := HostScope{ScopeKey: "key", GUID: "guid", Hostname: "a"}
	poll := func(seq, start int, withUnit bool) *readSnapshot {
		cy.BeginCycle()
		opts := []InstrumentOption{fields}
		if withUnit {
			opts = []InstrumentOption{WithMeasureSetFields(MeasureFieldSpec{Name: "age", Float: true}), WithUnit("seconds")}
		}
		g := meter.WithHostScope(scope).Vec("id").MeasureSetGauge("backup", opts...)
		for i := start; i < start+12; i++ {
			g.WithLabelValues(fmt.Sprint(i)).ObserveFields(map[string]float64{"age": float64(seq*100 + i)})
		}
		require.NoError(t, cy.CommitCycleSuccess())
		r := s.Read(ReadFlatten(), ReadHostScope(scope.ScopeKey))
		v, ok := r.Value("svc.backup_age", Labels{"id": "4", MeasureSetFieldLabel: "age"})
		require.True(t, ok)
		require.Equal(t, float64(seq*100+4), v)
		meta, ok := r.MetricMeta("svc.backup_age")
		require.True(t, ok)
		require.Equal(t, withUnit, meta.Float)
		if withUnit {
			require.Equal(t, "seconds", meta.Unit)
		} else {
			require.Empty(t, meta.Unit)
		}
		require.Equal(t, []HostScope{scope}, r.HostScopes())
		flat := s.(*storeView).core.snapshot.Load().collectorFlattenedSnapshot()
		require.NotNil(t, flat.index.measures)
		return flat
	}
	a := poll(1, 0, false)
	b := poll(2, 0, false)
	require.Same(t, a.index.measures, b.index.measures)
	require.NotSame(t, a.index.scalars[0], b.index.scalars[0])
	require.Same(t, a.index.scalars[0].seriesIdentity, b.index.scalars[0].seriesIdentity)
	c := poll(3, 0, true)
	require.NotSame(t, b.index.measures, c.index.measures)
	d := poll(4, 1, true)
	require.NotSame(t, c.index.measures, d.index.measures)
	scope.Hostname = "b"
	e := poll(5, 1, true)
	require.NotSame(t, d.index.measures, e.index.measures)
	require.Equal(t, "a", a.index.scalars[0].hostScope.Hostname)
	runtime.KeepAlive([]*readSnapshot{a, b, c, d, e})
}

// A live preceding reader permits reuse without allocating a new identity
// for every field. Allow headroom for maps, backing arrays and indexes.
func TestStableMeasureLayoutAllocations(t *testing.T) {
	store := NewCollectorStore()
	cycle := cycleController(t, store)
	gauge := store.Write().SnapshotMeter("").Vec("id").MeasureSetGauge("row", WithMeasureSetFields(MeasureFieldSpec{Name: "x"}))
	const rows = 512
	commit := func(value float64) {
		t.Helper()
		cycle.BeginCycle()
		for i := range rows {
			gauge.WithLabelValues(fmt.Sprint(i)).ObservePoint(MeasureSetPoint{Values: []float64{value}})
		}
		require.NoError(t, cycle.CommitCycleSuccess())
	}
	commit(1)
	held := store.Read(ReadFlatten())
	commit(2)
	snap := store.(*storeView).core.snapshot.Load()
	requireFlattenProjectionSeries(t, snap, rows)
	allocs := testing.AllocsPerRun(3, func() {
		benchmarkReaderCountSink = len(flattenSnapshot(snap).series)
	})
	require.Less(t, allocs, float64(64))
	runtime.KeepAlive(held)
}
