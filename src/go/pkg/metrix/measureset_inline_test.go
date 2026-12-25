// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// Rows and ordinary typed instruments can address the same series. A change of
// backing store must preserve write order, snapshots, identity and provenance.
func TestSingleRowIdentity(t *testing.T) {
	s := NewCollectorStore()
	cy := cycleController(t, s)
	remote := HostScope{ScopeKey: "remote", GUID: "remote-guid", Hostname: "remote-host"}
	m := s.Write().SnapshotMeter("svc").WithHostScope(remote).WithLabels(Label{Key: "site", Value: "east"})
	rows := NewRows[string](m, "age", "full")
	vec := m.Vec("id").MeasureSetGauge("age", WithMeasureSetFields(MeasureFieldSpec{Name: "full"}))
	write := func(v float64) {
		p := MeasureSetPoint{Values: []float64{v}}
		vec.WithLabelValues("db").ObservePoint(p)
		p.Values[0] = -100
	}
	add := func(v float64) {
		fields := map[string]float64{"full": v}
		rows.Add("db", fields, Label{Key: "id", Value: "db"})
		fields["full"] = -200
		rows.EndListing(true)
	}
	labels := Labels{"id": "db", "site": "east"}
	fields := Labels{"id": "db", "site": "east", MeasureSetFieldLabel: "full"}
	var identity SeriesIdentity
	check := func(raw, flat Reader, want float64) {
		t.Helper()
		_, ok := raw.Value("svc.age", labels)
		require.False(t, ok)
		p, ok := raw.MeasureSet("svc.age", labels)
		require.True(t, ok)
		require.Len(t, p.Values, 1)
		checkValue := func(got float64) {
			t.Helper()
			if math.IsNaN(want) {
				require.True(t, math.IsNaN(got))
			} else {
				require.Equal(t, want, got)
			}
		}
		checkValue(p.Values[0])
		p.Values[0] = -300
		p, ok = raw.MeasureSet("svc.age", labels)
		require.True(t, ok)
		checkValue(p.Values[0])
		v, ok := flat.Value("svc.age_full", fields)
		require.True(t, ok)
		checkValue(v)
		seen := 0
		flat.ForEachSeriesIdentity(func(id SeriesIdentity, meta SeriesMeta, name string, _ LabelView, v SampleValue) {
			seen++
			require.Equal(t, "svc.age_full", name)
			require.Equal(t, MetricKindGauge, meta.Kind)
			require.Equal(t, MetricKindMeasureSet, meta.SourceKind)
			require.Equal(t, FlattenRoleMeasureSetField, meta.FlattenRole)
			checkValue(v)
			if identity == (SeriesIdentity{}) {
				identity = id
			}
			require.Equal(t, identity, id)
		})
		require.Equal(t, 1, seen)
	}
	read := func() (Reader, Reader) {
		return s.Read(ReadHostScope(remote.ScopeKey)), s.Read(ReadFlatten(), ReadHostScope(remote.ScopeKey))
	}
	cy.BeginCycle()
	write(11)
	add(0)
	require.NoError(t, cy.CommitCycleSuccess())
	oldRaw, oldFlat := read()
	check(oldRaw, oldFlat, 0)
	cy.BeginCycle()
	rows.EndListing(false)
	require.NoError(t, cy.CommitCycleSuccess())
	gapRaw, gapFlat := read()
	check(gapRaw, gapFlat, math.NaN())
	cy.BeginCycle()
	add(42)
	write(7)
	require.NoError(t, cy.CommitCycleSuccess())
	raw, flat := read()
	check(raw, flat, 7)
	check(oldRaw, oldFlat, 0)
	check(gapRaw, gapFlat, math.NaN())
}

func TestSingleRowValidation(t *testing.T) {
	s := NewCollectorStore()
	cy := cycleController(t, s)
	m := s.Write().SnapshotMeter("")
	gauge := m.Gauge("temperature")
	labels := m.LabelSet(Label{Key: "id", Value: "a"})
	rows := NewRows[int](m, "age", "full")
	cy.BeginCycle()
	require.Panics(t, func() { gauge.Observe(math.NaN()) })
	require.Panics(t, func() { gauge.Observe(math.NaN(), labels) })
	require.Panics(t, func() { rows.Add(1, map[string]float64{"full": math.Inf(1)}) })
	cy.AbortCycle()
	cy.BeginCycle()
	rows.Add(1, nil, Label{Key: MeasureSetFieldLabel, Value: "bad"})
	require.Panics(t, func() { rows.EndListing(true) })
	cy.AbortCycle()
	require.False(t, rows.Known(1))
}

func TestSingleRowConflict(t *testing.T) {
	for _, first := range []bool{false, true} {
		s := NewCollectorStore()
		cy := cycleController(t, s)
		m := s.Write().SnapshotMeter("")
		rows := NewRows[int](m, "age", "full")
		cy.BeginCycle()
		ordinary := m.Gauge("age")
		if first {
			ordinary.Observe(123)
		}
		rows.Add(1, nil)
		rows.EndListing(true)
		if !first {
			ordinary.Observe(123)
		}
		require.ErrorContains(t, cy.CommitCycleSuccess(), "conflicting instrument kinds")
		require.False(t, rows.Known(1))
	}
}

func TestSingleRowOtherSemantics(t *testing.T) {
	s := NewCollectorStore()
	cy := cycleController(t, s)
	spec := WithMeasureSetFields(MeasureFieldSpec{Name: "x"})
	current := s.Write().StatefulMeter("").MeasureSetGauge("queue", spec)
	counter := s.Write().SnapshotMeter("").MeasureSetCounter("requests", spec)
	for i := 1; i <= 3; i++ {
		cy.BeginCycle()
		current.AddField("x", 2)
		counter.ObserveTotalFields(map[string]float64{"x": float64(i * 4)})
		require.NoError(t, cy.CommitCycleSuccess())
		mustMeasureSet(t, s.Read(), "queue", nil, []float64{float64(i * 2)})
		if i > 1 {
			v, ok := s.Read(ReadFlatten()).Delta("requests_x", Labels{MeasureSetFieldLabel: "x"})
			require.True(t, ok)
			require.Equal(t, float64(4), v)
		}
	}
}
