// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scopedWrite struct {
	scope HostScope
	name  string
	id    string
}

// scopedSeriesKey names a committed series in test expectations: scope key, name and id label.
func scopedSeriesKey(scopeKey, name, id string) string {
	return scopeKey + "|" + name + "|" + id
}

func committedHostScopes(t *testing.T, core *storeCore) map[string]HostScope {
	t.Helper()
	got := make(map[string]HostScope)
	for _, series := range core.snapshot.Load().series {
		require.Len(t, series.labels, 1)
		got[scopedSeriesKey(series.hostScopeKey, series.name, series.labels[0].Value)] = series.hostScope
	}
	return got
}

// requireSettledHostScopes checks that every committed series of a settled scope holds the
// settled metadata, which is what lets a commit skip the walk over all series.
func requireSettledHostScopes(t *testing.T, core *storeCore) {
	t.Helper()
	for _, series := range core.snapshot.Load().series {
		if settled, ok := core.settledHostScopes[series.hostScopeKey]; ok {
			require.Equalf(t, settled, series.hostScope, "series %q", series.key)
		}
	}
}

func TestCommitHostScopeRefresh(t *testing.T) {
	scope := func(key, hostname, region string) HostScope {
		return HostScope{
			ScopeKey: key,
			GUID:     "guid-" + key,
			Hostname: hostname,
			Labels:   map[string]string{"region": region},
		}
	}
	a1, a2 := scope("a", "host-a", "east"), scope("a", "host-a-renamed", "east")
	b1, b2 := scope("b", "host-b", "east"), scope("b", "host-b", "west")
	c1 := scope("c", "host-c", "east")
	unscoped := HostScope{}

	tests := map[string]struct {
		expireAfter uint64
		cycles      [][]scopedWrite
		want        map[string]HostScope
	}{
		"scope written again after idle cycles with changed metadata": {
			cycles: [][]scopedWrite{
				{{a1, "m", "1"}, {a1, "m", "2"}, {b1, "m", "1"}},
				{{b1, "m", "1"}},
				{{b1, "m", "1"}},
				{{a2, "m", "1"}},
			},
			want: map[string]HostScope{
				scopedSeriesKey("a", "svc.m", "1"): a2,
				scopedSeriesKey("a", "svc.m", "2"): a2,
				scopedSeriesKey("b", "svc.m", "1"): b1,
			},
		},
		"unwritten scope settled by a walk then changed": {
			cycles: [][]scopedWrite{
				{{a1, "m", "1"}, {b1, "m", "1"}},
				{{b2, "m", "1"}},
				{{a2, "n", "1"}},
			},
			want: map[string]HostScope{
				scopedSeriesKey("a", "svc.m", "1"): a2,
				scopedSeriesKey("a", "svc.n", "1"): a2,
				scopedSeriesKey("b", "svc.m", "1"): b2,
			},
		},
		"several scopes change in one commit": {
			cycles: [][]scopedWrite{
				{{a1, "m", "1"}, {a1, "n", "1"}, {b1, "m", "1"}, {b1, "n", "1"}, {c1, "m", "1"}, {c1, "n", "1"}},
				{{a2, "m", "1"}, {b2, "n", "1"}, {c1, "m", "1"}},
			},
			want: map[string]HostScope{
				scopedSeriesKey("a", "svc.m", "1"): a2,
				scopedSeriesKey("a", "svc.n", "1"): a2,
				scopedSeriesKey("b", "svc.m", "1"): b2,
				scopedSeriesKey("b", "svc.n", "1"): b2,
				scopedSeriesKey("c", "svc.m", "1"): c1,
				scopedSeriesKey("c", "svc.n", "1"): c1,
			},
		},
		"series created in the commit that changes metadata": {
			cycles: [][]scopedWrite{
				{{a1, "m", "1"}},
				{{a2, "m", "2"}},
			},
			want: map[string]HostScope{
				scopedSeriesKey("a", "svc.m", "1"): a2,
				scopedSeriesKey("a", "svc.m", "2"): a2,
			},
		},
		"metadata changes back": {
			cycles: [][]scopedWrite{
				{{a1, "m", "1"}, {a1, "m", "2"}},
				{{a2, "m", "1"}},
				{{a1, "m", "2"}},
			},
			want: map[string]HostScope{
				scopedSeriesKey("a", "svc.m", "1"): a1,
				scopedSeriesKey("a", "svc.m", "2"): a1,
			},
		},
		"unscoped series beside a changing scope": {
			cycles: [][]scopedWrite{
				{{unscoped, "m", "1"}, {a1, "m", "1"}},
				{{unscoped, "m", "1"}},
				{{unscoped, "m", "2"}, {a2, "m", "2"}},
			},
			want: map[string]HostScope{
				scopedSeriesKey("", "svc.m", "1"):  unscoped,
				scopedSeriesKey("", "svc.m", "2"):  unscoped,
				scopedSeriesKey("a", "svc.m", "1"): a2,
				scopedSeriesKey("a", "svc.m", "2"): a2,
			},
		},
		"scope returns with changed metadata after its series expired": {
			expireAfter: 1,
			cycles: [][]scopedWrite{
				{{a1, "m", "1"}, {b1, "m", "1"}},
				{{b1, "m", "1"}},
				{{b1, "m", "1"}},
				{{a2, "m", "2"}, {b1, "m", "1"}},
				{{a2, "m", "2"}, {b2, "m", "1"}},
			},
			want: map[string]HostScope{
				scopedSeriesKey("a", "svc.m", "2"): a2,
				scopedSeriesKey("b", "svc.m", "1"): b2,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var opts []CollectorStoreOption
			if tc.expireAfter > 0 {
				opts = append(opts, WithExpireAfterSuccessCycles(tc.expireAfter))
			}
			s := NewCollectorStore(opts...)
			core := collectorStoreViewForTest(t, s).core
			cc := cycleController(t, s)
			meter := s.Write().SnapshotMeter("svc")

			for _, cycle := range tc.cycles {
				cc.BeginCycle()
				for _, w := range cycle {
					meter.WithHostScope(w.scope).WithLabels(Label{Key: "id", Value: w.id}).Gauge(w.name).Observe(1)
				}
				require.NoError(t, cc.CommitCycleSuccess())
				requireSettledHostScopes(t, core)
			}

			assert.Equal(t, tc.want, committedHostScopes(t, core))
		})
	}
}

// TestCommitSettledHostScopes pins which commits walk all series for host scopes (a walk
// rebuilds the settled map) and what the settled scopes hold afterwards: the scopes of the
// series the walk visited, written or not, so an unwritten scope does not force another walk
// when it is next written unchanged, and a scope whose series are gone leaves the map.
func TestCommitSettledHostScopes(t *testing.T) {
	scope := func(key, hostname string) HostScope {
		return HostScope{
			ScopeKey: key,
			GUID:     "guid-" + key,
			Hostname: hostname,
		}
	}
	a1 := scope("a", "host-a")
	b1, b2 := scope("b", "host-b"), scope("b", "host-b-renamed")
	c1 := scope("c", "host-c")

	tests := map[string]struct {
		expireAfter uint64
		cycles      [][]HostScope
		wantWalked  []bool
		want        map[string]HostScope
	}{
		"an unwritten scope stays settled after a walk": {
			cycles:     [][]HostScope{{a1, b1}, {b2}},
			wantWalked: []bool{true, true},
			want:       map[string]HostScope{"a": a1, "b": b2},
		},
		"unchanged scopes need no walk": {
			cycles:     [][]HostScope{{a1, b1}, {a1}, {b1}, {a1, b1}, {}},
			wantWalked: []bool{true, false, false, false, false},
			want:       map[string]HostScope{"a": a1, "b": b1},
		},
		"a scope whose series expired leaves at the next walk": {
			expireAfter: 1,
			cycles:      [][]HostScope{{a1}, {b1}, {b1}, {b1, c1}},
			wantWalked:  []bool{true, true, false, true},
			want:        map[string]HostScope{"b": b1, "c": c1},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var opts []CollectorStoreOption
			if tc.expireAfter > 0 {
				opts = append(opts, WithExpireAfterSuccessCycles(tc.expireAfter))
			}
			s := NewCollectorStore(opts...)
			core := collectorStoreViewForTest(t, s).core
			cc := cycleController(t, s)
			meter := s.Write().SnapshotMeter("svc")

			walked := make([]bool, 0, len(tc.cycles))
			for _, cycle := range tc.cycles {
				before := reflect.ValueOf(core.settledHostScopes).UnsafePointer()
				cc.BeginCycle()
				for _, scope := range cycle {
					meter.WithHostScope(scope).Gauge("m").Observe(1)
				}
				require.NoError(t, cc.CommitCycleSuccess())
				requireSettledHostScopes(t, core)
				walked = append(walked, reflect.ValueOf(core.settledHostScopes).UnsafePointer() != before)
			}

			assert.Equal(t, tc.wantWalked, walked)
			assert.Equal(t, tc.want, core.settledHostScopes)
		})
	}
}

func TestCommitHostScopeUnchangedClonesNoSeries(t *testing.T) {
	s := NewCollectorStore()
	core := collectorStoreViewForTest(t, s).core
	cc := cycleController(t, s)
	meter := s.Write().SnapshotMeter("svc")
	a := HostScope{
		ScopeKey: "a",
		GUID:     "guid-a",
		Hostname: "host-a",
		Labels:   map[string]string{"region": "east"},
	}
	write := func(id string) {
		meter.WithHostScope(a).WithLabels(Label{Key: "id", Value: id}).Gauge("m").Observe(1)
	}

	cc.BeginCycle()
	for _, id := range []string{"1", "2", "3"} {
		write(id)
	}
	require.NoError(t, cc.CommitCycleSuccess())
	before := core.snapshot.Load().series

	// The scope is written with the same metadata: only the written series is replaced.
	cc.BeginCycle()
	write("1")
	require.NoError(t, cc.CommitCycleSuccess())
	after := core.snapshot.Load().series

	replaced := make(map[string]bool, len(after))
	for key, series := range after {
		replaced[scopedSeriesKey(series.hostScopeKey, series.name, series.labels[0].Value)] = before[key] != series
	}
	assert.Equal(t, map[string]bool{
		scopedSeriesKey("a", "svc.m", "1"): true,
		scopedSeriesKey("a", "svc.m", "2"): false,
		scopedSeriesKey("a", "svc.m", "3"): false,
	}, replaced)
}

// requireCommittedDescriptors checks the descriptor invariants a commit establishes: every
// series holds a descriptor of its own name, and the one its name is registered with.
func requireCommittedDescriptors(t *testing.T, core *storeCore) {
	t.Helper()
	for _, series := range core.snapshot.Load().series {
		require.NotNilf(t, series.desc, "series %q", series.key)
		require.Equalf(t, series.name, series.desc.name, "series %q descriptor name", series.key)
		require.Samef(t, core.instruments[series.name], series.desc, "series %q descriptor", series.key)
	}
	for name, desc := range core.instruments {
		require.Equalf(t, name, desc.name, "instruments[%q] descriptor name", name)
	}
}

func TestCommitRebuildsAfterExpiryAcrossAbort(t *testing.T) {
	store := NewCollectorStore(WithExpireAfterSuccessCycles(1))
	core := collectorStoreViewForTest(t, store).core
	cycle := cycleController(t, store)
	gauge := store.Write().SnapshotMeter("svc").Vec("id").Gauge("value")
	commit := func(ids ...string) {
		t.Helper()
		cycle.BeginCycle()
		for i, id := range ids {
			gauge.WithLabelValues(id).Observe(float64(i + 1))
		}
		require.NoError(t, cycle.CommitCycleSuccess())
	}
	commit("keep", "expire")
	old := store.Read(ReadRaw())
	commit("keep")
	require.True(t, core.rebuildSeries)
	cycle.BeginCycle()
	gauge.WithLabelValues("aborted").Observe(3)
	cycle.AbortCycle()
	require.True(t, core.rebuildSeries)
	commit("keep")
	assert.False(t, core.rebuildSeries)
	current := store.Read(ReadRaw())
	mustValue(t, current, "svc.value", Labels{"id": "keep"}, 1)
	mustValue(t, old, "svc.value", Labels{"id": "expire"}, 2)
	for _, id := range []string{"expire", "aborted"} {
		_, ok := current.Value("svc.value", Labels{"id": id})
		assert.False(t, ok)
	}
}

func TestCommitCanonicalDescriptors(t *testing.T) {
	type unitsByName map[string]string

	tests := map[string]struct {
		run       func(t *testing.T, s CollectorStore, cc CycleController)
		wantUnits unitsByName
		wantNames []string
	}{
		"retained series of several names take their canonical descriptors": {
			run: func(t *testing.T, s CollectorStore, cc CycleController) {
				meter := s.Write().SnapshotMeter("svc")
				// Handles declaring units, cached from an aborted cycle before the names commit.
				cc.BeginCycle()
				mBytes := meter.WithLabels(Label{Key: "id", Value: "1"}).Gauge("m", WithUnit("bytes"))
				nSeconds := meter.WithLabels(Label{Key: "id", Value: "1"}).Gauge("n", WithUnit("seconds"))
				cc.AbortCycle()

				cc.BeginCycle()
				for _, id := range []string{"1", "2", "3"} {
					meter.WithLabels(Label{Key: "id", Value: id}).Gauge("m").Observe(1)
					meter.WithLabels(Label{Key: "id", Value: id}).Gauge("n").Observe(1)
					meter.WithLabels(Label{Key: "id", Value: id}).Gauge("o").Observe(1)
				}
				require.NoError(t, cc.CommitCycleSuccess())

				// One series of m and of n is written with a unit; the canonical descriptor of
				// each name gains it, and the retained series of the name follow.
				cc.BeginCycle()
				mBytes.Observe(2)
				nSeconds.Observe(2)
				require.NoError(t, cc.CommitCycleSuccess())
			},
			wantUnits: unitsByName{"svc.m": "bytes", "svc.n": "seconds", "svc.o": ""},
			wantNames: []string{"svc.m", "svc.n", "svc.o"},
		},
		"a new series and a retained series of one name share the canonical descriptor": {
			run: func(t *testing.T, s CollectorStore, cc CycleController) {
				meter := s.Write().SnapshotMeter("svc")
				cc.BeginCycle()
				mBytes := meter.WithLabels(Label{Key: "id", Value: "2"}).Gauge("m", WithUnit("bytes"))
				cc.AbortCycle()

				cc.BeginCycle()
				meter.WithLabels(Label{Key: "id", Value: "1"}).Gauge("m").Observe(1)
				require.NoError(t, cc.CommitCycleSuccess())

				cc.BeginCycle()
				mBytes.Observe(2)
				require.NoError(t, cc.CommitCycleSuccess())
			},
			wantUnits: unitsByName{"svc.m": "bytes"},
			wantNames: []string{"svc.m"},
		},
		"a superseding kind replaces every series of the name": {
			run: func(t *testing.T, s CollectorStore, cc CycleController) {
				cc.BeginCycle()
				for _, id := range []string{"1", "2"} {
					s.Write().SnapshotMeter("svc").WithLabels(Label{Key: "id", Value: id}).Gauge("m").Observe(1)
				}
				s.Write().SnapshotMeter("svc").Gauge("o").Observe(1)
				require.NoError(t, cc.CommitCycleSuccess())

				cc.BeginCycle()
				s.Write().StatefulMeter("svc").WithLabels(Label{Key: "id", Value: "3"}).Counter("m").Add(1)
				require.NoError(t, cc.CommitCycleSuccess())
			},
			wantUnits: unitsByName{"svc.m": "", "svc.o": ""},
			wantNames: []string{"svc.m", "svc.o"},
		},
		"an unwritten name keeps its descriptor while its series live": {
			run: func(t *testing.T, s CollectorStore, cc CycleController) {
				meter := s.Write().SnapshotMeter("svc")
				cc.BeginCycle()
				for _, id := range []string{"1", "2", "3"} {
					meter.WithLabels(Label{Key: "id", Value: id}).Gauge("idle", WithUnit("bytes")).Observe(1)
				}
				require.NoError(t, cc.CommitCycleSuccess())

				// More commits than the descriptor grace, all writing another name.
				for range 5 {
					cc.BeginCycle()
					meter.Gauge("busy").Observe(1)
					require.NoError(t, cc.CommitCycleSuccess())
				}
			},
			wantUnits: unitsByName{"svc.idle": "bytes", "svc.busy": ""},
			wantNames: []string{"svc.busy", "svc.idle"},
		},
		"histograms with observed bounds keep one descriptor per name": {
			run: func(t *testing.T, s CollectorStore, cc CycleController) {
				meter := s.Write().SnapshotMeter("svc")
				point := HistogramPoint{
					Count:   1,
					Sum:     1,
					Buckets: []BucketPoint{{UpperBound: 1, CumulativeCount: 1}, {UpperBound: 2, CumulativeCount: 1}},
				}
				cc.BeginCycle()
				hSeconds := meter.WithLabels(Label{Key: "id", Value: "1"}).Histogram("h", WithUnit("seconds"))
				cc.AbortCycle()

				for range 2 {
					cc.BeginCycle()
					for _, id := range []string{"1", "2"} {
						meter.WithLabels(Label{Key: "id", Value: id}).Histogram("h").ObservePoint(point)
					}
					meter.WithLabels(Label{Key: "id", Value: "1"}).Histogram("h2").ObservePoint(point)
					require.NoError(t, cc.CommitCycleSuccess())
				}
				cc.BeginCycle()
				hSeconds.ObservePoint(point)
				require.NoError(t, cc.CommitCycleSuccess())
			},
			wantUnits: unitsByName{"svc.h": "seconds", "svc.h2": ""},
			wantNames: []string{"svc.h", "svc.h2"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			s := NewCollectorStore(WithExpireAfterSuccessCycles(100), WithDescriptorGraceCycles(1))
			core := collectorStoreViewForTest(t, s).core
			cc := cycleController(t, s)

			tc.run(t, s, cc)

			requireCommittedDescriptors(t, core)
			units := make(unitsByName)
			for _, series := range core.snapshot.Load().series {
				units[series.name] = series.desc.meta.Unit
			}
			assert.Equal(t, tc.wantUnits, units)
			names := make([]string, 0, len(core.instruments))
			for name := range core.instruments {
				names = append(names, name)
			}
			assert.ElementsMatch(t, tc.wantNames, names)
			// Every name keeps live series in these cases, so no descriptor is ever evicted.
			assert.Zero(t, s.Read().CollectMeta().EvictedDescriptors)
		})
	}
}
