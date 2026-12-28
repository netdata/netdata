// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckSnapshotGuardAndClock(t *testing.T) {
	st := NewCollectorStore()
	managed, ok := AsCycleManagedStore(st)
	require.True(t, ok)
	cy := managed.CycleController()
	m := st.Write().SnapshotMeter("svc")
	fixed := m.MeasureSetGauge("fixed", WithMeasureSetFields(MeasureFieldSpec{Name: "reading"}))
	rows := NewRows[string](m, "rows", "reading")
	values := map[string]SampleValue{"reading": 0}
	ordinary := m.Gauge("normal")
	meta := st.Read().CollectMeta()

	for _, write := range []func(){
		func() { fixed.ObserveOptional(nil) },
		func() { fixed.ObserveExpected(nil) },
		func() { fixed.ObserveOptional(values) },
		func() { rows.Add("leak", values) },
		func() { rows.EndListing(true) },
		func() { rows.EndPoll(3) },
	} {
		require.PanicsWithValue(t, errCycleInactive, write)
	}
	checkMembership(t, managed, func() {
		require.PanicsWithValue(t, errCycleActive, cy.BeginCycle)
		require.PanicsWithValue(t, errCycleActive, func() { checkMembership(t, st, func() {}) })
		require.PanicsWithValue(t, errCycleInactive, func() { fixed.ObserveFields(values) })
		require.PanicsWithValue(t, errCycleInactive, func() { ordinary.Observe(1) })
		fixed.ObserveOptional(values)
		rows.Add("a", values, Label{Key: "id", Value: "a"})
		rows.EndListing(true)
		require.False(t, rows.Known("a"))
	})
	require.True(t, rows.Known("a"))
	require.False(t, rows.Known("leak"))
	require.Equal(t, meta, st.Read().CollectMeta())
	_, found := st.Read(ReadRaw()).MeasureSet("svc.fixed", nil)
	require.False(t, found)
	_, found = st.Read(ReadRaw()).MeasureSet("svc.rows", Labels{"id": "a"})
	require.False(t, found)
	require.PanicsWithValue(t, errCycleInactive, func() { fixed.ObserveOptional(nil) })
	cy.BeginCycle()
	require.PanicsWithValue(t, errCycleActive, func() { checkMembership(t, st, func() {}) })
	fixed.ObserveOptional(nil)
	rows.EndListing(false)
	require.NoError(t, cy.CommitCycleSuccess())
	require.Equal(t, uint64(1), st.Read().CollectMeta().LastAttemptSeq)
	require.Equal(t, uint64(1), st.Read().CollectMeta().LastSuccessSeq)
	mustMeasureSet(t, st.Read(), "svc.fixed", nil, []float64{math.NaN()})
	mustMeasureSet(t, st.Read(), "svc.rows", Labels{"id": "a"}, []float64{math.NaN()})
}

func TestCheckSnapshotPanicAndRetry(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	m := st.Write().SnapshotMeter("svc")
	fields := WithMeasureSetFields(MeasureFieldSpec{Name: "reading"})
	known := m.MeasureSetGauge("known", fields)
	fresh := m.MeasureSetGauge("fresh", fields)
	rows := NewRows[string](m, "rows", "reading")
	pending := NewRows[string](m, "other", "reading")
	checkMembership(t, st, func() {
		known.ObserveExpected(nil)
		rows.Add("old", nil)
		rows.EndListing(true)
	})
	before := st.Read().CollectMeta()
	require.PanicsWithValue(t, "interrupted", func() {
		checkMembership(t, st, func() {
			fresh.ObserveOptional(map[string]SampleValue{"reading": 0})
			known.ObserveExpected(nil)
			rows.Add("new", nil)
			rows.EndListing(true)
			pending.Add("unfinished", nil)
			panic("interrupted")
		})
	})
	require.Equal(t, before, st.Read().CollectMeta())
	require.True(t, rows.Known("old"))
	require.False(t, rows.Known("new"))
	require.False(t, pending.Known("unfinished"))
	cy.BeginCycle()
	fresh.ObserveOptional(nil)
	known.ObserveOptional(nil)
	pending.EndListing(true)
	require.NoError(t, cy.CommitCycleSuccess())
	mustMeasureSet(t, st.Read(), "svc.known", nil, []float64{math.NaN()})
	_, ok := st.Read().MeasureSet("svc.fresh", nil)
	require.False(t, ok)
	require.False(t, pending.Known("unfinished"))
	checkMembership(t, st, func() {
		rows.Add("new", nil)
		rows.EndListing(true)
		fresh.ObserveExpected(nil)
	})
	require.False(t, rows.Known("old"))
	require.True(t, rows.Known("new"))
	cy.BeginCycle()
	fresh.ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	mustMeasureSet(t, st.Read(), "svc.fresh", nil, []float64{math.NaN()})
}

func TestCheckSnapshotIsStoreLocal(t *testing.T) {
	a, b := NewCollectorStore(), NewCollectorStore()
	fields := WithMeasureSetFields(MeasureFieldSpec{Name: "reading"})
	makeGauge := func(st CollectorStore) SnapshotMeasureSetGauge {
		return st.Write().SnapshotMeter("svc").MeasureSetGauge("fixed", fields)
	}
	ga, gb := makeGauge(a), makeGauge(b)
	cb := cycleController(t, b)
	checkMembership(t, a, func() {
		ga.ObserveExpected(nil)
		require.PanicsWithValue(t, errCycleInactive, func() { gb.ObserveExpected(nil) })
		cb.BeginCycle()
		gb.ObserveOptional(map[string]SampleValue{"reading": 7})
		require.NoError(t, cb.CommitCycleSuccess())
	})
	mustMeasureSet(t, b.Read(), "svc.fixed", nil, []float64{7})
	require.Zero(t, a.Read().CollectMeta().LastSuccessSeq)
}

func TestCheckSnapshotConcurrentFixedWrites(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	m := st.Write().SnapshotMeter("svc")
	g := m.MeasureSetGauge("test", WithMeasureSetFields(MeasureFieldSpec{Name: "reading"}))
	write := func() {
		done := make(chan struct{})
		for range 8 {
			go func() {
				g.ObserveOptional(map[string]SampleValue{"reading": 5})
				done <- struct{}{}
			}()
		}
		for range 8 {
			<-done
		}
	}
	cy.BeginCycle()
	write()
	cy.AbortCycle()
	cy.BeginCycle()
	g.ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	_, found := st.Read().MeasureSet("svc.test", nil)
	require.False(t, found)
	checkMembership(t, st, write)
	cy.BeginCycle()
	g.ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	mustMeasureSet(t, st.Read(), "svc.test", nil, []float64{math.NaN()})
}

func TestGaugeScopeFieldOwnership(t *testing.T) {
	for _, n := range []int{1, 8, 9, 64} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			st := NewCollectorStore()
			cy := cycleController(t, st)
			m := st.Write().SnapshotMeter("svc")
			specs := make([]MeasureFieldSpec, n)
			fields := make(map[string]SampleValue, n)
			want := make([]SampleValue, n)
			for i := range n {
				name := "v" + strconv.Itoa(i)
				specs[i].Name = name
				want[i] = float64(i + 1)
				fields[name] = want[i]
			}
			normal := m.MeasureSetGauge("normal", WithMeasureSetFields(specs...))
			fixed := m.MeasureSetGauge("fixed", WithMeasureSetFields(specs...))
			cy.BeginCycle()
			normal.ObserveFields(fields)
			fixed.ObserveOptional(fields)
			clear(fields)
			require.NoError(t, cy.CommitCycleSuccess())
			mustMeasureSet(t, st.Read(), "svc.normal", nil, want)
			mustMeasureSet(t, st.Read(), "svc.fixed", nil, want)
			cy.BeginCycle()
			fixed.ObserveOptional(nil)
			require.NoError(t, cy.CommitCycleSuccess())
			for i := range want {
				want[i] = math.NaN()
			}
			mustMeasureSet(t, st.Read(), "svc.fixed", nil, want)
		})
	}
}

func checkMembership(t *testing.T, st CollectorStore, fn func()) {
	t.Helper()
	require.NoError(t, runCheck(st, func() error {
		fn()
		return nil
	}))
}
