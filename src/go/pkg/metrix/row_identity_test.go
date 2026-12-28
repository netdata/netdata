// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRowsLabelsAtomic(t *testing.T) {
	for _, check := range []bool{false, true} {
		for _, empty := range []bool{false, true} {
			name := "poll"
			if check {
				name = "check"
			}
			if empty {
				name += "/unlabeled"
			}
			t.Run(name, func(t *testing.T) {
				st := NewCollectorStore()
				cy := cycleController(t, st)
				m := st.Write().SnapshotMeter("svc").WithLabels(Label{Key: "site", Value: "west"})
				rows := NewRows[string](m, "load", "reading")
				opt := m.MeasureSetGauge("peer", WithMeasureSetFields(MeasureFieldSpec{Name: "reading"}))
				a, b := Label{Key: "id", Value: "app"}, Label{Key: "zone", Value: "a"}
				left, right := []Label{a, b}, []Label{b, a}
				if empty {
					left, right = nil, nil
				}
				add := func(int) error {
					opt.ObserveOptional(map[string]SampleValue{"reading": 3})
					rows.Add(" app ", map[string]SampleValue{"reading": 1}, left...)
					rows.Add("app", map[string]SampleValue{"reading": 2}, right...)
					rows.EndListing(true)
					return nil
				}
				var err error
				if check {
					err = CheckSnapshot(t.Context(), st, func(context.Context) (int, error) { return 1, nil }, add)
				} else {
					cy.BeginCycle()
					require.NoError(t, add(1))
					err = cy.CommitCycleSuccess()
				}
				require.ErrorContains(t, err, "svc.load")
				require.ErrorContains(t, err, "same labels")
				require.False(t, rows.Known("app"))
				require.False(t, rows.Known(" app "))
				require.Zero(t, st.Read().CollectMeta().LastSuccessSeq)
				cy.BeginCycle()
				opt.ObserveOptional(nil)
				rows.Add("app", map[string]SampleValue{"reading": 3}, left...)
				rows.Add("app", map[string]SampleValue{"reading": 4}, left...)
				rows.EndListing(true)
				require.NoError(t, cy.CommitCycleSuccess())
				_, ok := st.Read().MeasureSet("svc.peer", Labels{"site": "west"})
				require.False(t, ok)
				labels := Labels{"site": "west"}
				if !empty {
					labels["id"] = "app"
					labels["zone"] = "a"
				}
				mustMeasureSet(t, st.Read(), "svc.load", labels, []float64{4})
			})
		}
	}
}

func TestRowsLabelsMembershipBoundary(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	rows := NewRows[string](st.Write().SnapshotMeter("svc"), "load", "reading")
	add := func(k string, v SampleValue) {
		rows.Add(k, map[string]SampleValue{"reading": v}, Label{Key: "id", Value: "app"})
	}
	labels := Labels{"id": "app"}
	cy.BeginCycle()
	add("old", 1)
	rows.EndPoll(2)
	require.NoError(t, cy.CommitCycleSuccess())
	cy.BeginCycle()
	add("new", 2)
	rows.EndPoll(2)
	require.ErrorContains(t, cy.CommitCycleSuccess(), "same labels")
	require.True(t, rows.Known("old"))
	require.False(t, rows.Known("new"))
	_, fresh := st.Read().MeasureSet("svc.load", labels)
	require.False(t, fresh)
	mustMeasureSet(t, st.Read(ReadRaw()), "svc.load", labels, []float64{1})
	cy.BeginCycle()
	add("new", 2)
	rows.EndListing(false)
	require.NoError(t, cy.CommitCycleSuccess())
	require.False(t, rows.Known("new"))
	mustMeasureSet(t, st.Read(), "svc.load", labels, []float64{math.NaN()})
	cy.BeginCycle()
	rows.EndPoll(2)
	require.NoError(t, cy.CommitCycleSuccess())
	require.True(t, rows.Known("old"), "rejection and incomplete listing must not count as misses")
	cy.BeginCycle()
	add("new", 3)
	rows.EndPoll(2)
	require.NoError(t, cy.CommitCycleSuccess())
	require.False(t, rows.Known("old"))
	require.True(t, rows.Known("new"))
	mustMeasureSet(t, st.Read(), "svc.load", labels, []float64{3})
	cy.BeginCycle()
	add("replacement", 4)
	rows.EndListing(true)
	require.NoError(t, cy.CommitCycleSuccess())
	require.False(t, rows.Known("new"))
	mustMeasureSet(t, st.Read(), "svc.load", labels, []float64{4})
}
