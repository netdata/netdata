// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFixedAdmissionRollsBackOnFailedCommit(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	meter := st.Write().SnapshotMeter("svc")
	fields := WithMeasureSetFields(MeasureFieldSpec{Name: "reading"})
	expected := meter.MeasureSetGauge("expected", fields)
	discovered := meter.MeasureSetGauge("discovered", fields)
	cy.BeginCycle()
	meter.Gauge("conflict").Observe(1)
	require.NoError(t, cy.CommitCycleSuccess())

	cy.BeginCycle()
	expected.ObserveExpected(nil)
	discovered.ObserveOptional(map[string]float64{"reading": 0})
	meter.Gauge("conflict").Observe(2)
	meter.Counter("conflict").ObserveTotal(3)
	require.ErrorContains(t, cy.CommitCycleSuccess(), "conflicting instrument kinds")
	cy.BeginCycle()
	expected.ObserveOptional(nil)
	discovered.ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	for _, name := range []string{"svc.expected", "svc.discovered"} {
		_, ok := st.Read().MeasureSet(name, nil)
		require.False(t, ok)
	}
}

func TestFixedHostScopeAndSchema(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	m := st.Write().SnapshotMeter("db")
	node := m.WithHostScope(HostScope{ScopeKey: "node", GUID: "node-id", Hostname: "node"})
	fields := WithMeasureSetFields(MeasureFieldSpec{Name: "delay", Float: true}, MeasureFieldSpec{Name: "count"})
	a := m.MeasureSetGauge("query", fields, WithUnit("seconds"))
	b := node.MeasureSetGauge("query", fields, WithUnit("seconds"))
	cy.BeginCycle()
	a.ObserveExpected(nil)
	b.ObserveOptional(map[string]float64{"delay": math.NaN(), "count": math.NaN()})
	require.NoError(t, cy.CommitCycleSuccess())
	mustMeasureSet(t, st.Read(), "db.query", nil, []float64{math.NaN(), math.NaN()})
	_, ok := st.Read(ReadHostScope("node")).MeasureSet("db.query", nil)
	require.False(t, ok)
	meta, ok := st.Read(ReadFlatten()).MetricMeta("db.query_delay")
	require.True(t, ok)
	require.True(t, meta.Float)
	require.Equal(t, "seconds", meta.Unit)
	cy.BeginCycle()
	a.ObserveOptional(nil)
	b.ObserveOptional(map[string]float64{"delay": math.NaN(), "count": 0})
	require.NoError(t, cy.CommitCycleSuccess())
	mustMeasureSet(t, st.Read(), "db.query", nil, []float64{math.NaN(), math.NaN()})
	mustMeasureSet(t, st.Read(ReadHostScope("node")), "db.query", nil, []float64{math.NaN(), 0})
	cy.BeginCycle()
	b.ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	mustMeasureSet(t, st.Read(ReadHostScope("node")), "db.query", nil, []float64{math.NaN(), math.NaN()})
	_, ok = st.Read().MeasureSet("db.query", nil)
	require.False(t, ok, "omission without an observation must stay silent")
}

func TestFixedNoImplicitParticipation(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	meter := st.Write().SnapshotMeter("svc")
	gauge := meter.MeasureSetGauge("normal", WithMeasureSetFields(MeasureFieldSpec{Name: "reading"}))
	cy.BeginCycle()
	require.Panics(t, func() { gauge.ObserveFields(nil) })
	gauge.ObserveFields(map[string]float64{"reading": 42})
	require.NoError(t, cy.CommitCycleSuccess())
	cy.BeginCycle()
	gauge.ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	_, ok := st.Read().MeasureSet("svc.normal", nil)
	require.False(t, ok)
}

func TestFixedInvalidInputCannotAdmit(t *testing.T) {
	for name, invalid := range map[string]map[string]float64{"unknown": {"wrong": 0}, "infinite": {"reading": math.Inf(1)}, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			st := NewCollectorStore()
			cy := cycleController(t, st)
			meter := st.Write().SnapshotMeter("svc")
			fields := WithMeasureSetFields(MeasureFieldSpec{Name: "reading"})
			for _, fn := range []struct {
				name    string
				observe func(SnapshotMeasureSetGauge, map[string]SampleValue)
			}{
				{"optional", SnapshotMeasureSetGauge.ObserveOptional}, {"expected", SnapshotMeasureSetGauge.ObserveExpected},
			} {
				gauge := meter.MeasureSetGauge(fn.name, fields)
				cy.BeginCycle()
				require.Panics(t, func() { fn.observe(gauge, invalid) })
				require.NoError(t, cy.CommitCycleSuccess())
				cy.BeginCycle()
				gauge.ObserveOptional(nil)
				require.NoError(t, cy.CommitCycleSuccess())
				_, ok := st.Read().MeasureSet("svc."+fn.name, nil)
				require.False(t, ok, fn.name)
			}
		})
	}
}

func TestFixedRepeatedWrites(t *testing.T) {
	for _, first := range []string{"optional", "expected"} {
		t.Run(first, func(t *testing.T) {
			st := NewCollectorStore()
			cy := cycleController(t, st)
			m := st.Write().SnapshotMeter("svc")
			gauge := m.MeasureSetGauge("value", WithMeasureSetFields(MeasureFieldSpec{Name: "reading"}))
			observe := SnapshotMeasureSetGauge.ObserveOptional
			if first == "expected" {
				observe = SnapshotMeasureSetGauge.ObserveExpected
			}
			for i := range 3 {
				cy.BeginCycle()
				observe(gauge, map[string]float64{"reading": 42})
				gauge.ObserveOptional(nil)
				if i == 0 {
					cy.AbortCycle()
					cy.BeginCycle()
					gauge.ObserveOptional(nil)
					require.NoError(t, cy.CommitCycleSuccess())
					_, ok := st.Read().MeasureSet("svc.value", nil)
					require.False(t, ok)
					continue
				}
				require.NoError(t, cy.CommitCycleSuccess())
				mustMeasureSet(t, st.Read(), "svc.value", nil, []float64{math.NaN()})
			}
		})
	}
}

func TestFixedInvalidDetection(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	m := st.Write().SnapshotMeter("svc")
	fields := WithMeasureSetFields(MeasureFieldSpec{Name: "reading"})
	gauge := m.MeasureSetGauge("value", fields)
	require.Panics(t, func() { checkMembership(t, st, func() { gauge.ObserveExpected(map[string]float64{"bad": 1}) }) })
	require.Panics(t, func() {
		checkMembership(t, st, func() { gauge.ObserveOptional(map[string]float64{"bad": math.NaN()}) })
	})
	cy.BeginCycle()
	gauge.ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	_, ok := st.Read().MeasureSet("svc.value", nil)
	require.False(t, ok)
	checkMembership(t, st, func() { gauge.ObserveExpected(nil) })
	require.Panics(t, func() {
		checkMembership(t, st, func() { gauge.ObserveOptional(map[string]float64{"reading": math.Inf(-1)}) })
	})
}

func TestFixedVectorLabels(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	m := st.Write().SnapshotMeter("svc")
	vec := m.Vec("mode").MeasureSetGauge("readings", WithMeasureSetFields(MeasureFieldSpec{Name: "value"}))
	checkMembership(t, st, func() { vec.WithLabelValues("a").ObserveOptional(map[string]float64{"value": 0}) })
	cy.BeginCycle()
	vec.WithLabelValues("a").ObserveOptional(nil)
	vec.WithLabelValues("b").ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	mustMeasureSet(t, st.Read(), "svc.readings", Labels{"mode": "a"}, []float64{math.NaN()})
	_, ok := st.Read().MeasureSet("svc.readings", Labels{"mode": "b"})
	require.False(t, ok)
}

func TestFixedWrappedHandle(t *testing.T) {
	type wrapped struct{ SnapshotMeasureSetGauge }
	st := NewCollectorStore()
	g := st.Write().SnapshotMeter("svc").MeasureSetGauge("value", WithMeasureSetFields(MeasureFieldSpec{Name: "reading"}))
	cy := cycleController(t, st)
	w := wrapped{g}
	checkMembership(t, st, func() { w.ObserveExpected(nil) })
	cy.BeginCycle()
	w.ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	mustMeasureSet(t, st.Read(), "svc.value", nil, []float64{math.NaN()})
}

func TestFixedHandleLifetime(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	m := st.Write().SnapshotMeter("svc")
	fields := WithMeasureSetFields(MeasureFieldSpec{Name: "value"})
	old := m.MeasureSetGauge("sample", fields)
	replacement := m.MeasureSetGauge("sample", fields)
	checkMembership(t, st, func() { old.ObserveExpected(nil) })
	cy.BeginCycle()
	replacement.ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	_, found := st.Read().MeasureSet("svc.sample", nil)
	require.False(t, found)
	cy.BeginCycle()
	old.ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	mustMeasureSet(t, st.Read(), "svc.sample", nil, []float64{math.NaN()})
}
