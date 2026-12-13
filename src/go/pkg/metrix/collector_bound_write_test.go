// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"fmt"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeFunc is a scalar write method value: Observe, Set, Add or ObserveTotal.
type writeFunc = func(SampleValue, ...LabelSet)

// TestBoundWriteAllocs proves that a gauge or counter handle written without call-site labels
// allocates nothing on a warm store, on its first write of a cycle and on repeated writes.
func TestBoundWriteAllocs(t *testing.T) {
	const handles = 101
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	scope := HostScope{
		ScopeKey: "vm/a",
		GUID:     "guid-a",
		Hostname: "a",
		Labels:   map[string]string{"zone": "z1"},
	}
	id := func(i int) Label { return Label{Key: "id", Value: fmt.Sprint(i)} }
	tests := map[string]struct {
		handle func(w Writer, i int) writeFunc
	}{
		"snapshot gauge": {
			handle: func(w Writer, i int) writeFunc { return w.SnapshotMeter("svc").WithLabels(id(i)).Gauge("g").Observe },
		},
		"stateful gauge set": {
			handle: func(w Writer, i int) writeFunc { return w.StatefulMeter("svc").WithLabels(id(i)).Gauge("g").Set },
		},
		"snapshot counter": {
			handle: func(w Writer, i int) writeFunc {
				return w.SnapshotMeter("svc").WithLabels(id(i)).Counter("c").ObserveTotal
			},
		},
		"vec gauge": {
			handle: func(w Writer, i int) writeFunc {
				return w.SnapshotMeter("svc").Vec("id").Gauge("g").WithLabelValues(fmt.Sprint(i)).Observe
			},
		},
		"merged label sets": {
			handle: func(w Writer, i int) writeFunc {
				job := w.SnapshotMeter("svc").WithLabels(Label{Key: "job", Value: "j"})
				return job.WithLabels(id(i)).Gauge("g").Observe
			},
		},
		"host-scoped vec counter": {
			handle: func(w Writer, i int) writeFunc {
				vec := w.SnapshotMeter("svc").WithHostScope(scope).Vec("id").Counter("c")
				return vec.WithLabelValues(fmt.Sprint(i)).ObserveTotal
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			s := NewCollectorStore()
			cc := cycleController(t, s)
			writes := make([]writeFunc, handles)
			for i := range writes {
				writes[i] = tc.handle(s.Write(), i)
			}
			writeBatch := func() {
				for i, write := range writes[1:] {
					write(SampleValue(i))
				}
			}

			var stats runtime.MemStats
			for cycle := range 4 {
				cc.BeginCycle()
				// Exclude the first write, which stages the host scope and its labels.
				writes[0](0)
				runtime.ReadMemStats(&stats)
				before := stats.Mallocs
				writeBatch()
				runtime.ReadMemStats(&stats)
				afterFirst := stats.Mallocs
				writeBatch()
				runtime.ReadMemStats(&stats)
				afterRepeated := stats.Mallocs
				require.NoError(t, cc.CommitCycleSuccess())
				if cycle == 0 {
					continue // a cold store grows its frame
				}
				assert.Zero(t, afterFirst-before, "first write of a cycle allocates (cycle %d)", cycle)
				assert.Zero(t, afterRepeated-afterFirst, "repeated write allocates (cycle %d)", cycle)
			}
		})
	}
}

// boundWriteHarness builds write funcs for one series either as a handle written without
// call-site labels (the bound path) or as an unlabeled handle written with a call-site label
// set (the general path). Both address the same series.
type boundWriteHarness struct {
	store CollectorStore
	cc    CycleController
	bound bool
}

func (h *boundWriteHarness) snapshotGauge(
	m SnapshotMeter,
	name string,
	labels []Label,
	opts ...InstrumentOption,
) writeFunc {
	if h.bound {
		return m.WithLabels(labels...).Gauge(name, opts...).Observe
	}
	g, set := m.Gauge(name, opts...), m.LabelSet(labels...)
	return func(v SampleValue, _ ...LabelSet) { g.Observe(v, set) }
}

func (h *boundWriteHarness) snapshotGaugeVec(m SnapshotMeter, name, key, value string) writeFunc {
	if h.bound {
		return m.Vec(key).Gauge(name).WithLabelValues(value).Observe
	}
	return h.snapshotGauge(m, name, []Label{{Key: key, Value: value}})
}

// statefulGauge returns the handle's Set and Add; Add always takes the general path.
func (h *boundWriteHarness) statefulGauge(m StatefulMeter, name string, labels []Label) (set, add writeFunc) {
	if h.bound {
		g := m.WithLabels(labels...).Gauge(name)
		return g.Set, g.Add
	}
	g, ls := m.Gauge(name), m.LabelSet(labels...)
	return func(v SampleValue, _ ...LabelSet) { g.Set(v, ls) }, func(v SampleValue, _ ...LabelSet) { g.Add(v, ls) }
}

func (h *boundWriteHarness) snapshotCounter(
	m SnapshotMeter,
	name string,
	labels []Label,
	opts ...InstrumentOption,
) writeFunc {
	if h.bound {
		return m.WithLabels(labels...).Counter(name, opts...).ObserveTotal
	}
	c, set := m.Counter(name, opts...), m.LabelSet(labels...)
	return func(v SampleValue, _ ...LabelSet) { c.ObserveTotal(v, set) }
}

func (h *boundWriteHarness) snapshotCounterVec(m SnapshotMeter, name, key, value string) writeFunc {
	if h.bound {
		return m.Vec(key).Counter(name).WithLabelValues(value).ObserveTotal
	}
	return h.snapshotCounter(m, name, []Label{{Key: key, Value: value}})
}

// statefulCounterAdd returns the handle's Add, which always takes the general path.
func (h *boundWriteHarness) statefulCounterAdd(m StatefulMeter, name string, labels []Label) writeFunc {
	if h.bound {
		return m.WithLabels(labels...).Counter(name).Add
	}
	c, set := m.Counter(name), m.LabelSet(labels...)
	return func(v SampleValue, _ ...LabelSet) { c.Add(v, set) }
}

type boundWriteCycle struct {
	write func()
	abort bool
	// want is what Read() shows after the cycle ends.
	want    map[string]SampleValue
	wantErr bool
}

// boundWriteObservation is everything a reader exposes after a cycle. Maps other than values
// are keyed by host scope key, then series or metric name.
type boundWriteObservation struct {
	commitErr  string
	values     map[string]SampleValue // default host scope, fresh series
	fresh      map[string]map[string]SampleValue
	raw        map[string]map[string]SampleValue
	deltas     map[string]map[string]SampleValue
	metricMeta map[string]map[string]MetricMeta
	hostScopes []HostScope
	collect    CollectMeta
}

func observeBoundWrites(s CollectorStore, commitErr error) boundWriteObservation {
	obs := boundWriteObservation{
		values:     readValues(s.Read()),
		fresh:      make(map[string]map[string]SampleValue),
		raw:        make(map[string]map[string]SampleValue),
		deltas:     make(map[string]map[string]SampleValue),
		metricMeta: make(map[string]map[string]MetricMeta),
		hostScopes: s.Read(ReadRaw()).HostScopes(),
		collect:    s.Read().CollectMeta(),
	}
	if commitErr != nil {
		obs.commitErr = commitErr.Error()
	}
	for _, scope := range obs.hostScopes {
		key := scope.ScopeKey
		r := s.Read(ReadRaw(), ReadHostScope(key))
		obs.fresh[key] = readValues(s.Read(ReadHostScope(key)))
		obs.raw[key] = readValues(r)
		obs.deltas[key] = make(map[string]SampleValue)
		obs.metricMeta[key] = make(map[string]MetricMeta)
		r.ForEachSeries(func(name string, labels LabelView, _ SampleValue) {
			if d, ok := r.Delta(name, labels.CloneMap()); ok {
				obs.deltas[key][name+fmt.Sprint(labels.CloneMap())] = d
			}
			if meta, ok := r.MetricMeta(name); ok {
				obs.metricMeta[key][name] = meta
			}
		})
	}
	return obs
}

// TestBoundWriteMatchesGeneralPath runs each scenario twice, once through bound handles and
// once through the general write path, and requires both the stated outcome and identical
// reader state after every cycle.
func TestBoundWriteMatchesGeneralPath(t *testing.T) {
	scopeA := HostScope{
		ScopeKey: "vm/a",
		GUID:     "guid-a",
		Hostname: "a",
		Labels:   map[string]string{"zone": "z1"},
	}
	scopeARenamed := HostScope{
		ScopeKey: "vm/a",
		GUID:     "guid-a",
		Hostname: "renamed",
	}
	scopeB := HostScope{
		ScopeKey: "vm/b",
		GUID:     "guid-b",
		Hostname: "b",
	}
	idA := []Label{{Key: "id", Value: "a"}}

	tests := map[string]func(h *boundWriteHarness) []boundWriteCycle{
		"repeated writes keep the last value": func(h *boundWriteHarness) []boundWriteCycle {
			sm, stm := h.store.Write().SnapshotMeter("svc"), h.store.Write().StatefulMeter("svc")
			g := h.snapshotGauge(sm, "g", idA)
			c := h.snapshotCounter(sm, "c", idA)
			set, _ := h.statefulGauge(stm, "sg", idA)
			return []boundWriteCycle{
				{
					write: func() {
						g(1)
						c(10)
						set(5)
						g(2)
						c(20)
						set(6)
						g(3)
						c(30)
						set(7)
					},
					want: map[string]SampleValue{"svc.g{id=a}": 3, "svc.c{id=a}": 30, "svc.sg{id=a}": 7},
				},
				{
					write: func() { g(4); c(40); c(45) },
					want:  map[string]SampleValue{"svc.g{id=a}": 4, "svc.c{id=a}": 45, "svc.sg{id=a}": 7},
				},
			}
		},
		"handle skipped for cycles then written again": func(h *boundWriteHarness) []boundWriteCycle {
			sm := h.store.Write().SnapshotMeter("svc")
			g := h.snapshotGauge(sm, "g", idA)
			c := h.snapshotCounter(sm, "c", idA)
			other := h.snapshotGauge(sm, "other", nil)
			return []boundWriteCycle{
				{write: func() { g(1); c(1) }, want: map[string]SampleValue{"svc.g{id=a}": 1, "svc.c{id=a}": 1}},
				{write: func() { other(1) }, want: map[string]SampleValue{"svc.other{}": 1}},
				{write: func() { other(2) }, want: map[string]SampleValue{"svc.other{}": 2}},
				{write: func() { g(2); c(5) }, want: map[string]SampleValue{"svc.g{id=a}": 2, "svc.c{id=a}": 5}},
			}
		},
		"abort discards bound writes": func(h *boundWriteHarness) []boundWriteCycle {
			sm, stm := h.store.Write().SnapshotMeter("svc"), h.store.Write().StatefulMeter("svc")
			g := h.snapshotGauge(sm, "g", idA)
			set, _ := h.statefulGauge(stm, "sg", idA)
			return []boundWriteCycle{
				{write: func() { g(1); set(1) }, want: map[string]SampleValue{"svc.g{id=a}": 1, "svc.sg{id=a}": 1}},
				{
					write: func() { g(2); set(2); g(3); set(3) },
					abort: true,
					want:  map[string]SampleValue{"svc.sg{id=a}": 1},
				},
				{write: func() { set(4) }, want: map[string]SampleValue{"svc.sg{id=a}": 4}},
				{write: func() { g(5) }, want: map[string]SampleValue{"svc.g{id=a}": 5, "svc.sg{id=a}": 4}},
			}
		},
		"failed commit discards bound writes": func(h *boundWriteHarness) []boundWriteCycle {
			sm, stm := h.store.Write().SnapshotMeter("svc"), h.store.Write().StatefulMeter("svc")
			g := h.snapshotGauge(sm.WithHostScope(scopeA), "g", idA)
			c := h.snapshotCounter(sm.WithHostScope(scopeA), "c", idA)
			set, _ := h.statefulGauge(stm, "sg", idA)
			conflictingGauge := h.snapshotGauge(sm.WithHostScope(scopeARenamed), "g", idA)
			conflictingCounter := h.snapshotCounter(sm.WithHostScope(scopeARenamed), "c", idA)
			return []boundWriteCycle{
				{write: func() { g(1); c(1); set(1) }, want: map[string]SampleValue{"svc.sg{id=a}": 1}},
				{
					write: func() {
						g(2)
						set(2)
						conflictingGauge(9)
						conflictingCounter(9)
						g(3)
						c(3)
						set(3)
					},
					wantErr: true,
					want:    map[string]SampleValue{"svc.sg{id=a}": 1},
				},
				{write: func() { g(4); c(4); g(5); c(5); set(5) }, want: map[string]SampleValue{"svc.sg{id=a}": 5}},
			}
		},
		"name written as two kinds is dropped": func(h *boundWriteHarness) []boundWriteCycle {
			sm := h.store.Write().SnapshotMeter("svc")
			var g, c, ok writeFunc
			return []boundWriteCycle{
				{
					// A second kind for a name can only be declared inside a cycle.
					write: func() {
						g, c, ok = h.snapshotGauge(
							sm,
							"m",
							idA,
						), h.snapshotCounter(
							sm,
							"m",
							idA,
						), h.snapshotGauge(
							sm,
							"ok",
							nil,
						)
						g(1)
						c(2)
						g(3)
						c(4)
						ok(1)
					},
					want: map[string]SampleValue{"svc.ok{}": 1},
				},
				{write: func() { g(5); g(6) }, want: map[string]SampleValue{"svc.m{id=a}": 6}},
			}
		},
		"compatible second handle on the same key": func(h *boundWriteHarness) []boundWriteCycle {
			sm := h.store.Write().SnapshotMeter("svc")
			var a, b writeFunc
			return []boundWriteCycle{
				// A handle declared in an aborted cycle keeps a descriptor the registry never
				// installed, so b gets a distinct compatible one and the two merge per write.
				{
					write: func() { a = h.snapshotGauge(sm, "g", idA); a(100) },
					abort: true,
					want:  map[string]SampleValue{},
				},
				{
					write: func() {
						b = h.snapshotGauge(sm, "g", idA, WithDescription("described"))
						a(1)
						b(2)
						a(3)
					},
					want: map[string]SampleValue{"svc.g{id=a}": 3},
				},
				{write: func() { b(4); a(5); a(6); b(7) }, want: map[string]SampleValue{"svc.g{id=a}": 7}},
				{write: func() { a(8); a(9) }, want: map[string]SampleValue{"svc.g{id=a}": 9}},
			}
		},
		"incompatible second handle on the same key": func(h *boundWriteHarness) []boundWriteCycle {
			sm, stm := h.store.Write().SnapshotMeter("svc"), h.store.Write().StatefulMeter("svc")
			var a, b writeFunc
			return []boundWriteCycle{
				{
					// A second authority for a name can only be declared inside a cycle. A new
					// name with two incompatible authorities is dropped for the cycle.
					write: func() {
						a = h.snapshotGauge(sm, "g", idA)
						b, _ = h.statefulGauge(stm, "g", idA)
						a(1)
						b(2)
						a(3)
						b(4)
					},
					want: map[string]SampleValue{},
				},
				{write: func() { a(5); a(6) }, want: map[string]SampleValue{"svc.g{id=a}": 6}},
				// The committed authority is observed alongside an incompatible one: fails.
				{write: func() { a(7); b(8); a(9) }, wantErr: true, want: map[string]SampleValue{}},
			}
		},
		"compatible second counter handle on the same key": func(h *boundWriteHarness) []boundWriteCycle {
			sm := h.store.Write().SnapshotMeter("svc")
			var a, b writeFunc
			return []boundWriteCycle{
				{
					write: func() { a = h.snapshotCounter(sm, "c", idA); a(100) },
					abort: true,
					want:  map[string]SampleValue{},
				},
				{
					write: func() {
						b = h.snapshotCounter(sm, "c", idA, WithDescription("described"))
						a(1)
						b(2)
						a(3)
					},
					want: map[string]SampleValue{"svc.c{id=a}": 3},
				},
				{write: func() { b(4); a(5); a(6); b(7) }, want: map[string]SampleValue{"svc.c{id=a}": 7}},
			}
		},
		"incompatible second counter handle on the same key": func(h *boundWriteHarness) []boundWriteCycle {
			sm, stm := h.store.Write().SnapshotMeter("svc"), h.store.Write().StatefulMeter("svc")
			var a, b writeFunc
			return []boundWriteCycle{
				{
					// The stateful counter stages the key first, so the bound snapshot writes conflict.
					write: func() {
						a = h.snapshotCounter(sm, "c", idA)
						b = h.statefulCounterAdd(stm, "c", idA)
						b(2)
						a(1)
						a(3)
					},
					want: map[string]SampleValue{},
				},
				{write: func() { a(5); a(6) }, want: map[string]SampleValue{"svc.c{id=a}": 6}},
				{write: func() { b(1); a(7); a(8) }, wantErr: true, want: map[string]SampleValue{}},
			}
		},
		"stateful set mixed with add": func(h *boundWriteHarness) []boundWriteCycle {
			set, add := h.statefulGauge(h.store.Write().StatefulMeter("svc"), "sg", idA)
			return []boundWriteCycle{
				{write: func() { set(5); add(2); set(10); add(1) }, want: map[string]SampleValue{"svc.sg{id=a}": 11}},
				{write: func() { add(4); set(1); add(2); set(3) }, want: map[string]SampleValue{"svc.sg{id=a}": 3}},
				{write: func() { add(4) }, want: map[string]SampleValue{"svc.sg{id=a}": 7}},
			}
		},
		"host-scoped meters partition one series name": func(h *boundWriteHarness) []boundWriteCycle {
			sm := h.store.Write().SnapshotMeter("svc")
			def := h.snapshotGauge(sm, "g", idA)
			a := h.snapshotGauge(sm.WithHostScope(scopeA), "g", idA)
			b := h.snapshotGauge(sm.WithHostScope(scopeB), "g", idA)
			return []boundWriteCycle{
				{write: func() { def(1); a(2); b(3); a(4) }, want: map[string]SampleValue{"svc.g{id=a}": 1}},
				{write: func() { b(5); b(6) }, want: map[string]SampleValue{}},
			}
		},
		"handle created inside a cycle": func(h *boundWriteHarness) []boundWriteCycle {
			sm := h.store.Write().SnapshotMeter("svc")
			var late writeFunc
			return []boundWriteCycle{
				{
					write: func() { late = h.snapshotGauge(sm, "late", idA); late(1); late(2) },
					want:  map[string]SampleValue{"svc.late{id=a}": 2},
				},
				{write: func() { late(3) }, want: map[string]SampleValue{"svc.late{id=a}": 3}},
			}
		},
	}

	// Scenarios that depend on which frame an entry pointer belongs to run for both kinds: each
	// kind has its own slab and its own bound-write fast path.
	type vecFunc func(h *boundWriteHarness, m SnapshotMeter, name, key, value string) writeFunc
	kinds := map[string]vecFunc{
		"gauge":   (*boundWriteHarness).snapshotGaugeVec,
		"counter": (*boundWriteHarness).snapshotCounterVec,
	}
	for kind, vec := range kinds {
		tests[kind+" vec handles"] = func(h *boundWriteHarness) []boundWriteCycle {
			sm := h.store.Write().SnapshotMeter("svc")
			x, y := vec(h, sm, "m", "id", "x"), vec(h, sm, "m", "id", "y")
			xAgain := vec(h, sm, "m", "id", "x")
			return []boundWriteCycle{
				{
					write: func() { x(1); y(2); xAgain(3) },
					want:  map[string]SampleValue{"svc.m{id=x}": 3, "svc.m{id=y}": 2},
				},
				{write: func() { xAgain(4); x(5) }, want: map[string]SampleValue{"svc.m{id=x}": 5}},
				// Reversed order: y now stages into the slab slot x used in an earlier cycle.
				{write: func() { y(10); x(11) }, want: map[string]SampleValue{"svc.m{id=x}": 11, "svc.m{id=y}": 10}},
			}
		}
		tests[kind+" frame dropped between a handle's writes"] = func(h *boundWriteHarness) []boundWriteCycle {
			sm := h.store.Write().SnapshotMeter("svc")
			m := vec(h, sm, "m", "id", "a")
			burst := make([]writeFunc, 2*frameShrinkMinPeak)
			for i := range burst {
				burst[i] = vec(h, sm, "burst", "id", fmt.Sprint(i))
			}
			return []boundWriteCycle{
				{
					write: func() {
						m(1)
						for _, b := range burst {
							b(1)
						}
					},
					want: func() map[string]SampleValue {
						want := map[string]SampleValue{"svc.m{id=a}": 1}
						for i := range burst {
							want[fmt.Sprintf("svc.burst{id=%d}", i)] = 1
						}
						return want
					}(),
				},
				{write: func() {}, want: map[string]SampleValue{}},
				{write: func() { m(2); m(3) }, want: map[string]SampleValue{"svc.m{id=a}": 3}},
			}
		}
	}

	for name, scenario := range tests {
		t.Run(name, func(t *testing.T) {
			var runs [2][]boundWriteObservation
			for i, bound := range []bool{true, false} {
				s := NewCollectorStore()
				h := &boundWriteHarness{
					store: s,
					cc:    cycleController(t, s),
					bound: bound,
				}
				for n, cycle := range scenario(h) {
					h.cc.BeginCycle()
					cycle.write()
					var err error
					if cycle.abort {
						h.cc.AbortCycle()
					} else {
						err = h.cc.CommitCycleSuccess()
					}
					require.Equal(t, cycle.wantErr, err != nil, "bound=%v cycle %d: commit error %v", bound, n, err)
					obs := observeBoundWrites(s, err)
					require.Equal(t, cycle.want, obs.values, "bound=%v cycle %d", bound, n)
					runs[i] = append(runs[i], obs)
				}
			}
			assert.Equal(t, runs[1], runs[0], "bound handles and the general path disagree")
		})
	}
}

func TestBoundWriteOutsideCycle(t *testing.T) {
	s := NewCollectorStore()
	cc := cycleController(t, s)
	g := s.Write().SnapshotMeter("svc").Gauge("g")
	c := s.Write().SnapshotMeter("svc").Counter("c")

	require.PanicsWithValue(t, errCycleInactive, func() { g.Observe(1) })
	require.PanicsWithValue(t, errCycleInactive, func() { c.ObserveTotal(1) })

	cc.BeginCycle()
	g.Observe(1)
	c.ObserveTotal(1)
	require.NoError(t, cc.CommitCycleSuccess())

	// The handles remember a staged entry of the ended cycle; it must not be written.
	require.PanicsWithValue(t, errCycleInactive, func() { g.Observe(2) })
	require.PanicsWithValue(t, errCycleInactive, func() { c.ObserveTotal(2) })
	assert.Equal(t, map[string]SampleValue{"svc.g{}": 1, "svc.c{}": 1}, readValues(s.Read()))
}

// TestBoundWriteRuntimeStoreUsesGeneralPath checks (internal state is the only signal) that a
// runtime store handle never fills its boundSeries: runtime writes do not stage per cycle.
func TestBoundWriteRuntimeStoreUsesGeneralPath(t *testing.T) {
	s := NewRuntimeStore()
	g := s.Write().StatefulMeter("rt").Gauge("g")
	g.Set(1)
	g.Set(2)

	mustValue(t, s.Read(), "rt.g", nil, 2)
	assert.Equal(t, boundSeries[stagedGauge]{}, g.(*statefulGaugeInstrument).bound)
}

// TestBoundWriteConcurrentHandle writes one handle from several goroutines (run with -race).
func TestBoundWriteConcurrentHandle(t *testing.T) {
	const (
		workers = 8
		writes  = 200
	)
	s := NewCollectorStore()
	cc := cycleController(t, s)
	shared := s.Write().SnapshotMeter("svc").Vec("id").Gauge("shared").WithLabelValues("s")
	counter := s.Write().SnapshotMeter("svc").Counter("c")

	for cycle := range 5 {
		cc.BeginCycle()
		var wg sync.WaitGroup
		for w := range workers {
			wg.Go(func() {
				own := s.Write().SnapshotMeter("svc").Vec("id").Gauge("own").WithLabelValues(fmt.Sprint(w))
				for i := range writes {
					shared.Observe(SampleValue(cycle))
					counter.ObserveTotal(SampleValue(cycle))
					own.Observe(SampleValue(w*1000 + i))
				}
			})
		}
		wg.Wait()
		require.NoError(t, cc.CommitCycleSuccess())

		want := map[string]SampleValue{"svc.shared{id=s}": SampleValue(cycle), "svc.c{}": SampleValue(cycle)}
		for w := range workers {
			want[fmt.Sprintf("svc.own{id=%d}", w)] = SampleValue(w*1000 + writes - 1)
		}
		assert.Equal(t, want, readValues(s.Read()), "cycle %d", cycle)
	}
}

// TestBoundWriteInvalidLabels checks that a handle whose label sets cannot merge panics on
// every write, as the general path does, and stages nothing.
func TestBoundWriteInvalidLabels(t *testing.T) {
	s := NewCollectorStore()
	cc := cycleController(t, s)
	m := s.Write().SnapshotMeter("svc")
	dup := m.WithLabels(Label{
		Key:   "id",
		Value: "a",
	}).WithLabels(Label{
		Key:   "id",
		Value: "b",
	})
	g, c := dup.Gauge("g"), dup.Counter("c")
	general := m.Gauge("general")
	setA, setB := m.LabelSet(Label{
		Key:   "id",
		Value: "a",
	}), m.LabelSet(Label{
		Key:   "id",
		Value: "b",
	})

	cc.BeginCycle()
	for range 2 {
		require.PanicsWithValue(t, errDuplicateLabelKey, func() { general.Observe(1, setA, setB) })
		require.PanicsWithValue(t, errDuplicateLabelKey, func() { g.Observe(1) })
		require.PanicsWithValue(t, errDuplicateLabelKey, func() { c.ObserveTotal(1) })
	}
	require.NoError(t, cc.CommitCycleSuccess())
	assert.Empty(t, readValues(s.Read(ReadRaw())))
}
