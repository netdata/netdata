// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSnapshotGaugeStagingOwnership(t *testing.T) {
	s := NewCollectorStore()
	cy := cycleController(t, s)
	meter := s.Write().SnapshotMeter("svc")
	remote := HostScope{ScopeKey: "remote", GUID: "remote-guid", Hostname: "remote-host"}
	spec := WithMeasureSetFields(MeasureFieldSpec{Name: "bytes"}, MeasureFieldSpec{Name: "seconds", Float: true})
	a := meter.MeasureSetGauge("payload", spec, WithUnit("alpha"))
	b := meter.WithHostScope(remote).MeasureSetGauge("payload", spec, WithUnit("alpha"))
	c := meter.MeasureSetGauge("other", spec, WithUnit("beta"))
	totals := meter.Vec("id").MeasureSetCounter("requests", WithMeasureSetFields(MeasureFieldSpec{Name: "done"}))
	point := MeasureSetPoint{Values: make([]float64, 2)}
	poll := func(i int, abort bool) {
		cy.BeginCycle()
		for j, g := range []SnapshotMeasureSetGauge{a, b, c} {
			point.Values[0], point.Values[1] = -1, -2
			g.ObservePoint(point)
			point.Values[0], point.Values[1] = float64(i+j), float64(i+j)+0.25
			g.ObservePoint(point)
			point.Values[0] = 9999
		}
		for j, id := range []string{"a", "b"} {
			totals.WithLabelValues(id).ObserveTotalFields(map[string]float64{"done": float64(i * (j + 1))})
		}
		if abort {
			cy.AbortCycle()
		} else {
			require.NoError(t, cy.CommitCycleSuccess())
		}
	}
	poll(1, false)
	old := s.Read()
	oldFlat := s.Read(ReadFlatten())
	oldRemote := s.Read(ReadHostScope(remote.ScopeKey))
	poll(999, true)
	for i := 2; i <= 64; i++ {
		poll(i, false)
	}
	mustMeasureSet(t, old, "svc.payload", nil, []float64{1, 1.25})
	mustMeasureSet(t, oldRemote, "svc.payload", nil, []float64{2, 2.25})
	mustMeasureSet(t, s.Read(), "svc.payload", nil, []float64{64, 64.25})
	for name, unit := range map[string]string{"payload": "alpha", "other": "beta"} {
		for field, flt := range map[string]bool{"bytes": false, "seconds": true} {
			m, ok := oldFlat.MetricMeta("svc." + name + "_" + field)
			require.True(t, ok)
			require.Equal(t, unit, m.Unit)
			require.Equal(t, flt, m.Float)
		}
	}
	v, ok := oldFlat.Value("svc.payload_seconds", measureSetFieldLabels("seconds"))
	require.True(t, ok)
	require.Equal(t, 1.25, v)
	for j, id := range []string{"a", "b"} {
		labels := Labels{"id": id, MeasureSetFieldLabel: "done"}
		mustNoDelta(t, oldFlat, "svc.requests_done", labels)
		mustDelta(t, s.Read(ReadFlatten()), "svc.requests_done", labels, float64(j+1))
	}
}
