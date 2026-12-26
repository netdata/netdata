// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"context"
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMembershipCommit(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	meter := st.Write().SnapshotMeter("")
	g := NewRows[string](meter, "load", "reading")
	opt := meter.MeasureSetGauge("optional", WithMeasureSetFields(MeasureFieldSpec{Name: "reading"}))
	add := func(key string) { g.Add(key, map[string]SampleValue{"reading": 7}, Label{Key: "entity", Value: key}) }
	cy.BeginCycle()
	add("x")
	g.EndListing(true)
	opt.ObserveOptional(map[string]SampleValue{"reading": 7})
	cy.AbortCycle()
	require.False(t, g.Known("x"))
	cy.BeginCycle()
	add("x")
	g.EndListing(true)
	opt.ObserveOptional(nil)
	require.NoError(t, cy.CommitCycleSuccess())
	_, found := st.Read().MeasureSet("optional", nil)
	require.False(t, found)
	warm, measured := st.Read().MeasureSet("load", Labels{"entity": "x"})
	require.True(t, measured)
	require.Equal(t, []float64{7}, warm.Values)
	require.True(t, g.Known("x"))
	cy.BeginCycle()
	g.EndListing(true)
	cy.AbortCycle()
	require.True(t, g.Known("x"))
	for i := range 4 {
		cy.BeginCycle()
		g.EndPoll(3)
		if i == 1 {
			cy.AbortCycle()
			continue
		}
		require.NoError(t, cy.CommitCycleSuccess())
		v, ok := st.Read().MeasureSet("load", Labels{"entity": "x"})
		if i < 3 {
			require.True(t, ok)
			require.Len(t, v.Values, 1)
			require.True(t, math.IsNaN(v.Values[0]))
		} else {
			require.False(t, ok)
		}
	}
}

func TestAbortUnfinished(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	g := NewRows[string](st.Write().SnapshotMeter(""), "load", "reading")
	cy.BeginCycle()
	g.Add("ghost", map[string]SampleValue{"reading": 7}, Label{Key: "entity", Value: "ghost"})
	cy.AbortCycle()
	cy.BeginCycle()
	g.EndListing(true)
	require.NoError(t, cy.CommitCycleSuccess())
	require.False(t, g.Known("ghost"))
}

func TestRowsRejectNaNKeys(t *testing.T) {
	for name, key := range map[string]any{
		"NaN":             math.NaN(),
		"struct with NaN": struct{ ID float64 }{ID: math.NaN()},
	} {
		t.Run(name, func(t *testing.T) {
			st := NewCollectorStore()
			cy := cycleController(t, st)
			rows := NewRows[any](st.Write().SnapshotMeter(""), "load", "reading")

			cy.BeginCycle()
			assert.PanicsWithValue(t, "metrix: row key must equal itself", func() {
				rows.Add(key, map[string]SampleValue{"reading": 7})
			})
			cy.AbortCycle()

			cy.BeginCycle()
			rows.EndListing(true)
			require.NoError(t, cy.CommitCycleSuccess())
			_, published := st.Read().MeasureSet("load", nil)
			assert.False(t, published, "an empty listing must not publish the aborted reading")
		})
	}
}

func TestFailedCommitRollsBackMembership(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	m := st.Write().SnapshotMeter("svc")
	g := NewRows[string](m, "load", "reading")
	cy.BeginCycle()
	m.Gauge("conflict").Observe(1)
	g.Add("old", nil, Label{Key: "entity", Value: "old"})
	g.EndListing(true)
	require.NoError(t, cy.CommitCycleSuccess())

	cy.BeginCycle()
	m.Gauge("conflict").Observe(2)
	m.Counter("conflict").ObserveTotal(3)
	g.Add("new", nil, Label{Key: "entity", Value: "new"})
	g.EndListing(true)
	require.ErrorContains(t, cy.CommitCycleSuccess(), "conflicting instrument kinds")
	require.True(t, g.Known("old"))
	require.False(t, g.Known("new"))
	cy.BeginCycle()
	g.EndListing(false)
	require.NoError(t, cy.CommitCycleSuccess())
	v, ok := st.Read().MeasureSet("svc.load", Labels{"entity": "old"})
	require.True(t, ok)
	require.True(t, math.IsNaN(v.Values[0]))
}

func TestRowCapture(t *testing.T) {
	store := NewCollectorStore()
	rows := NewRows[string](store.Write().SnapshotMeter("test"), "load", "reading")
	c := cycleController(t, store)
	c.BeginCycle()
	values := map[string]SampleValue{"reading": 1}
	for i, k := range []string{"a", "b"} {
		values["reading"] = float64(i + 1)
		rows.Add(k, values, Label{Key: "id", Value: k})
	}
	values["reading"] = 99
	rows.EndListing(true)
	require.NoError(t, c.CommitCycleSuccess())
	got := map[string]float64{}
	for _, k := range []string{"a", "b"} {
		v, ok := store.Read().MeasureSet("test.load", Labels{"id": k})
		require.True(t, ok)
		got[k] = v.Values[0]
	}

	require.Equal(t, map[string]float64{"a": 1, "b": 2}, got)
}

func TestRowCheck(t *testing.T) {
	store := NewCollectorStore()
	rows := NewRows[string](store.Write().SnapshotMeter("test"), "load", "reading")
	check := func(seed bool) error {
		return CheckSnapshot(t.Context(), store, func(context.Context) (bool, error) { return seed, nil }, func(present bool) error {
			if present {
				rows.Add("peer", map[string]SampleValue{"reading": 1}, Label{Key: "id", Value: "peer"})
			}
			rows.EndPoll(1)
			return nil
		})
	}
	require.NoError(t, check(true))
	require.True(t, rows.Known("peer"))
	require.NoError(t, check(false))
	require.True(t, rows.Known("peer"), "Check cannot spend a committed miss")
	c := cycleController(t, store)
	c.BeginCycle()
	rows.EndPoll(1)
	require.NoError(t, c.CommitCycleSuccess())
	require.False(t, rows.Known("peer"))
}

func TestRowCheckSchema(t *testing.T) {
	store := NewCollectorStore()
	rows := NewRows[string](store.Write().SnapshotMeter("test"), "load", "reading")
	require.Panics(t, func() {
		_ = CheckSnapshot(t.Context(), store, func(context.Context) (string, error) { return "peer", nil }, func(name string) error {
			rows.Add(name, map[string]SampleValue{"wrong": 1}, Label{Key: "id", Value: name})
			rows.EndListing(true)
			return nil
		})
	})
	require.False(t, rows.Known("peer"))
	c := cycleController(t, store)
	c.BeginCycle()
	rows.Add("peer", map[string]SampleValue{"reading": 1}, Label{Key: "id", Value: "peer"})
	rows.EndListing(true)
	require.NoError(t, c.CommitCycleSuccess())
	require.True(t, rows.Known("peer"))
}

func TestPartialAndNilRows(t *testing.T) {
	st := NewCollectorStore()
	c := cycleController(t, st)
	rows := NewRows[string](st.Write().SnapshotMeter("test"), "load", "reading")
	one := map[string]SampleValue{"reading": 1}
	add := func(key string, value map[string]SampleValue) { rows.Add(key, value, Label{Key: "id", Value: key}) }
	c.BeginCycle()
	add("a", one)
	rows.EndListing(true)
	require.NoError(t, c.CommitCycleSuccess())
	c.BeginCycle()
	add("b", one)
	add("a", one)
	add("a", nil)
	rows.EndListing(false)
	require.NoError(t, c.CommitCycleSuccess())
	require.True(t, rows.Known("a"))
	require.False(t, rows.Known("b"))
	mustMeasureSet(t, st.Read(), "test.load", Labels{"id": "a"}, []float64{math.NaN()})
	c.BeginCycle()
	add("a", one)
	rows.EndListing(true)
	c.AbortCycle()
	c.BeginCycle()
	rows.EndListing(false)
	require.NoError(t, c.CommitCycleSuccess())
	mustMeasureSet(t, st.Read(), "test.load", Labels{"id": "a"}, []float64{math.NaN()})
	checkMembership(t, st, func() { rows.EndListing(true) })
	require.False(t, rows.Known("a"))
}

func TestUnfinishedRowsFail(t *testing.T) {
	st := NewCollectorStore()
	cy := cycleController(t, st)
	rows := NewRows[string](st.Write().SnapshotMeter("svc"), "load", "reading")
	add := func() { rows.Add("a", map[string]SampleValue{"reading": 1}, Label{Key: "entity", Value: "a"}) }

	cy.BeginCycle()
	add()
	require.ErrorContains(t, cy.CommitCycleSuccess(), `"svc.load"`)
	require.False(t, rows.Known("a"))
	require.ErrorContains(t, CheckSnapshot(t.Context(), st,
		func(context.Context) (int, error) { return 0, nil },
		func(int) error { add(); return nil }), `"svc.load"`)
	require.False(t, rows.Known("a"))

	cy.BeginCycle()
	add()
	rows.EndListing(true)
	require.NoError(t, cy.CommitCycleSuccess())
	require.True(t, rows.Known("a"))
}

func TestCheckSnapshotInvalidLabels(t *testing.T) {
	st := NewCollectorStore()
	meter := st.Write().SnapshotMeter("svc")
	reserved := Label{Key: MeasureSetFieldLabel, Value: "bad"}
	fixed := meter.WithLabels(reserved).MeasureSetGauge("value", WithMeasureSetFields(MeasureFieldSpec{Name: "reading"}))
	rows := NewRows[string](meter.WithLabels(Label{Key: "site", Value: "east"}), "load", "reading")
	require.PanicsWithValue(t, errMeasureSetLabelKey, func() { checkMembership(t, st, func() { fixed.ObserveExpected(nil) }) })
	require.PanicsWithValue(t, errMeasureSetLabelKey, func() { checkMembership(t, st, func() { rows.Add("x", nil, reserved) }) })
	require.PanicsWithValue(t, errDuplicateLabelKey, func() { checkMembership(t, st, func() { rows.Add("x", nil, Label{Key: "site", Value: "west"}) }) })
	require.False(t, rows.Known("x"))
}

// A single surviving peer must not keep an entire burst's map alive.
// Ranging such a map would also scan the empty buckets on every poll.
func TestRowsReleaseLargeInventory(t *testing.T) {
	for name, result := range map[string]struct {
		partial bool
		abort   bool
	}{
		"gradual retirement":        {},
		"discard partial additions": {partial: true},
		"abort new additions":       {abort: true},
	} {
		t.Run(name, func(t *testing.T) {
			st := NewCollectorStore()
			rows := NewRows[int](st.Write().SnapshotMeter("svc"), "peers", "count")
			cy := cycleController(t, st)
			add := func(n int) {
				for i := range n {
					rows.Add(i, nil, Label{Key: "id", Value: strconv.Itoa(i)})
				}
			}
			cy.BeginCycle()
			add(1)
			rows.EndListing(true)
			require.NoError(t, cy.CommitCycleSuccess())

			cy.BeginCycle()
			add(2048)
			burst := rows.members
			rows.EndListing(!result.partial)
			if result.abort {
				cy.AbortCycle()
			} else {
				require.NoError(t, cy.CommitCycleSuccess())
			}
			if !result.abort && !result.partial {
				for n := 1024; n >= 1; n /= 2 {
					cy.BeginCycle()
					add(n)
					rows.EndListing(true)
					require.NoError(t, cy.CommitCycleSuccess())
				}
			}

			require.True(t, rows.Known(0))
			require.False(t, rows.Known(1))
			cy.BeginCycle()
			add(1)
			rows.Add(-1, nil, Label{Key: "id", Value: "new"})
			rows.EndListing(true)
			require.NoError(t, cy.CommitCycleSuccess())
			require.True(t, rows.Known(-1))
			mustMeasureSet(t, st.Read(), "svc.peers", Labels{"id": "0"}, []float64{math.NaN()})
			// A new admission should no longer write into the old backing map.
			_, reused := burst[-1]
			require.False(t, reused)
		})
	}
}
