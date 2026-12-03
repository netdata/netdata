// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// flattenedReaderDump is everything a flattened reader answers about one snapshot.
type flattenedReaderDump struct {
	Collect    CollectMeta
	HostScopes []HostScope
	Fresh      []HostScope
	Series     []flattenedDumpSeries
	Lookups    []flattenedDumpLookup
}

type flattenedDumpSeries struct {
	Identity SeriesIdentity
	Meta     SeriesMeta
	Name     string
	Labels   map[string]string
	Value    SampleValue
}

type flattenedDumpLookup struct {
	Key          string
	Value        SampleValue
	ValueOK      bool
	Delta        SampleValue
	DeltaOK      bool
	Meta         SeriesMeta
	MetaOK       bool
	MetricMeta   MetricMeta
	MetricMetaOK bool
	Family       bool
	Histogram    bool
}

// dumpFlattenedReader reads r through every entry point; lookups cover every series of all.
func dumpFlattenedReader(r Reader, all map[string]*committedSeries) flattenedReaderDump {
	dump := flattenedReaderDump{
		Collect:    r.CollectMeta(),
		HostScopes: r.HostScopes(),
		Fresh:      r.(FreshVisibleHostScopesReader).FreshVisibleHostScopes(),
	}
	r.ForEachSeriesIdentity(func(identity SeriesIdentity, meta SeriesMeta, name string, labels LabelView, v SampleValue) {
		dump.Series = append(dump.Series, flattenedDumpSeries{
			Identity: identity,
			Meta:     meta,
			Name:     name,
			Labels:   labels.CloneMap(),
			Value:    v,
		})
	})
	for _, key := range slices.Sorted(maps.Keys(all)) {
		s := all[key]
		labels := Labels{}
		for _, label := range s.labels {
			labels[label.Key] = label.Value
		}
		lookup := flattenedDumpLookup{Key: key}
		lookup.Value, lookup.ValueOK = r.Value(s.name, labels)
		lookup.Delta, lookup.DeltaOK = r.Delta(s.name, labels)
		lookup.Meta, lookup.MetaOK = r.SeriesMeta(s.name, labels)
		lookup.MetricMeta, lookup.MetricMetaOK = r.MetricMeta(s.name)
		_, lookup.Family = r.Family(s.name)
		_, lookup.Histogram = r.Histogram(s.name, labels)
		dump.Lookups = append(dump.Lookups, lookup)
	}
	return dump
}

// TestCollectorScalarOnlyFlattenMatchesProjection reads scalar-only snapshots through the
// flattened view the store serves (the snapshot itself) and through a flattened projection
// built from the same snapshot, and requires identical answers.
func TestCollectorScalarOnlyFlattenMatchesProjection(t *testing.T) {
	scopeA := HostScope{ScopeKey: "a", GUID: "guid-a", Hostname: "host-a"}
	scopeB := HostScope{ScopeKey: "b", GUID: "guid-b", Hostname: "host-b"}

	tests := map[string]struct {
		cycles func(t *testing.T, store CollectorStore, cc CycleController)
	}{
		"empty store": {
			cycles: func(*testing.T, CollectorStore, CycleController) {},
		},
		"fresh, stale and committed series across scopes": {
			cycles: func(t *testing.T, store CollectorStore, cc CycleController) {
				snapshot := store.Write().SnapshotMeter("svc")
				stateful := store.Write().StatefulMeter("svc")
				for n := range 3 {
					cc.BeginCycle()
					snapshot.WithLabels(Label{Key: "id", Value: "1"}).Gauge("load").Observe(SampleValue(n))
					snapshot.WithHostScope(scopeA).Counter("requests").ObserveTotal(SampleValue(10 * (n + 1)))
					if n == 0 {
						snapshot.WithHostScope(scopeB).Gauge("stale").Observe(1)
						snapshot.WithLabels(Label{Key: "id", Value: "2"}).Gauge("load").Observe(5)
					}
					stateful.WithHostScope(scopeB).Gauge("committed").Set(SampleValue(n))
					stateful.Counter("total").Add(2)
					require.NoError(t, cc.CommitCycleSuccess())
				}
			},
		},
		"failed attempt": {
			cycles: func(t *testing.T, store CollectorStore, cc CycleController) {
				meter := store.Write().SnapshotMeter("svc")
				for n := range 2 {
					cc.BeginCycle()
					meter.WithHostScope(scopeA).Counter("requests").ObserveTotal(SampleValue(n + 1))
					meter.Gauge("load").Observe(1)
					require.NoError(t, cc.CommitCycleSuccess())
				}
				cc.BeginCycle()
				meter.Gauge("load").Observe(2)
				cc.AbortCycle()
			},
		},
		"lost its last non-scalar series": {
			cycles: func(t *testing.T, store CollectorStore, cc CycleController) {
				meter := store.Write().SnapshotMeter("svc")
				for n := range defaultCollectorExpireAfterSuccessCycles + 1 {
					cc.BeginCycle()
					meter.Gauge("load").Observe(SampleValue(n))
					if n == 0 {
						meter.Histogram("latency", WithHistogramBounds(1)).ObservePoint(orderHistogramPoint(1))
					}
					require.NoError(t, cc.CommitCycleSuccess())
				}
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			store := NewCollectorStore()
			cc := cycleController(t, store)
			tc.cycles(t, store, cc)

			snapshot := collectorStoreViewForTest(t, store).core.snapshot.Load()
			require.True(t, scalarOnlySeries(snapshot.series), "fixture must be scalar-only")
			projection := attachCollectorSnapshot(flattenSnapshot(snapshot), nil)

			for _, scope := range []string{"", "a", "b", "foreign"} {
				for _, raw := range []bool{false, true} {
					opts := []ReadOption{ReadFlatten(), ReadHostScope(scope)}
					if raw {
						opts = append(opts, ReadRaw())
					}
					served := store.Read(opts...)
					require.Same(t, snapshot, served.(*collectorReader).snap, "scalar-only snapshot is its own flattened view")
					projected := &collectorReader{storeReader: storeReader{
						snap:         projection,
						raw:          raw,
						flattened:    true,
						hostScopeKey: scope,
					}}
					assert.Equalf(t, dumpFlattenedReader(projected, snapshot.series), dumpFlattenedReader(served, snapshot.series),
						"scope %q raw %v", scope, raw)
				}
			}
		})
	}
}

// TestCollectorFlattenedViewFollowsSeriesKinds pins which snapshots are their own flattened
// view across the transitions into and out of having non-scalar series.
func TestCollectorFlattenedViewFollowsSeriesKinds(t *testing.T) {
	store := NewCollectorStore(WithExpireAfterSuccessCycles(2))
	cc := cycleController(t, store)
	core := collectorStoreViewForTest(t, store).core
	meter := store.Write().SnapshotMeter("svc")

	steps := []struct {
		structured func()
		abort      bool
		self       bool
	}{
		{self: true},
		{structured: func() { meter.Histogram("h", WithHistogramBounds(1)).ObservePoint(orderHistogramPoint(1)) }},
		{},
		{abort: true},
		{structured: func() { meter.Summary("s").ObservePoint(SummaryPoint{Count: 1, Sum: 1}) }},
		{structured: func() {
			meter.StateSet("st", WithStateSetStates("a")).ObserveStateSet(StateSetPoint{States: map[string]bool{"a": true}})
		}},
		{},
		{self: true},
		{self: true, abort: true},
	}
	for n, step := range steps {
		cc.BeginCycle()
		meter.Gauge("load").Observe(SampleValue(n))
		if step.structured != nil {
			step.structured()
		}
		if step.abort {
			cc.AbortCycle()
		} else {
			require.NoError(t, cc.CommitCycleSuccess())
		}
		snapshot := core.snapshot.Load()
		flattened := store.Read(ReadFlatten()).(*collectorReader).snap
		assert.Equalf(t, step.self, flattened == snapshot, "step %d: flattened view is the snapshot itself", n)
	}
}
