// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain fails the package when any test wrote the read-only aggregates that gauge and
// counter series share: such a write would show in every one of those series.
func TestMain(m *testing.M) {
	code := m.Run()
	if code == 0 && !reflect.DeepEqual(*noSeriesAggregates, seriesAggregates{}) {
		fmt.Fprintln(os.Stderr, "metrix: a test wrote the shared noSeriesAggregates value")
		code = 1
	}
	os.Exit(code)
}

// seriesByName returns the unlabeled series of name in snap.
func seriesByName(t *testing.T, snap *readSnapshot, name string) *committedSeries {
	t.Helper()
	var found *committedSeries
	for _, series := range snapshotSeriesView(snap) {
		if series.name == name && len(series.labels) == 0 {
			require.Nilf(t, found, "more than one series of %q", name)
			found = series
		}
	}
	require.NotNilf(t, found, "no series of %q", name)
	return found
}

// layoutStores returns, per store kind, a writer that commits one generation of a series of
// every kind (values vary with gen) and returns the snapshot it published.
func layoutStores() map[string]func(t *testing.T) func(gen int) *readSnapshot {
	writeAll := func(meter StatefulMeter, gen int) {
		v := SampleValue(gen + 1)
		meter.Gauge("g").Set(v)
		meter.Counter("c").Add(v)
		meter.Histogram("h", WithHistogramBounds(1, 2)).Observe(v)
		meter.Summary("s", WithSummaryQuantiles(0.5)).Observe(v)
		meter.StateSet("st", WithStateSetStates("a", "b")).Enable([]string{"a", "b"}[gen%2])
		meter.MeasureSetGauge("msg", WithMeasureSetFields(MeasureFieldSpec{Name: "f"})).SetField("f", v)
		meter.MeasureSetCounter("msc", WithMeasureSetFields(MeasureFieldSpec{Name: "f"})).AddField("f", v)
	}
	return map[string]func(t *testing.T) func(gen int) *readSnapshot{
		"collector store": func(t *testing.T) func(gen int) *readSnapshot {
			s := NewCollectorStore()
			core := collectorStoreViewForTest(t, s).core
			cc := cycleController(t, s)
			meter := s.Write().StatefulMeter("svc")
			// A unit-declaring handle cached before the name commits: writing it later
			// changes the canonical descriptor, which clones the retained series too.
			cc.BeginCycle()
			gBytes := meter.WithLabels(Label{Key: "id", Value: "2"}).Gauge("g", WithUnit("bytes"))
			cc.AbortCycle()
			return func(gen int) *readSnapshot {
				cc.BeginCycle()
				writeAll(meter, gen)
				if gen == 2 {
					gBytes.Set(1)
				}
				require.NoError(t, cc.CommitCycleSuccess())
				return core.snapshot.Load()
			}
		},
		"runtime store": func(t *testing.T) func(gen int) *readSnapshot {
			s := NewRuntimeStore()
			core := s.(*runtimeStoreView).core
			meter := s.Write().StatefulMeter("svc")
			return func(gen int) *readSnapshot {
				writeAll(meter, gen)
				return core.snapshot.Load()
			}
		},
	}
}

var (
	layoutScalarNames    = []string{"svc.g", "svc.c"}
	layoutNonScalarNames = []string{"svc.h", "svc.s", "svc.st", "svc.msg", "svc.msc"}
)

func TestSeriesIdentitySharedAcrossGenerations(t *testing.T) {
	for name, newStore := range layoutStores() {
		t.Run(name, func(t *testing.T) {
			write := newStore(t)
			snaps := make([]*readSnapshot, 0, 4)
			for gen := range 4 {
				snaps = append(snaps, write(gen))
			}
			for _, name := range append(slices.Clone(layoutScalarNames), layoutNonScalarNames...) {
				first := seriesByName(t, snaps[0], name)
				for gen, snap := range snaps[1:] {
					series := seriesByName(t, snap, name)
					assert.NotSamef(t, first, series, "%s generation %d is the same series object", name, gen+1)
					assert.Samef(t, first.seriesIdentity, series.seriesIdentity, "%s generation %d identity", name, gen+1)
				}
			}
		})
	}
}

func TestSeriesAggregatesOwnership(t *testing.T) {
	for name, newStore := range layoutStores() {
		t.Run(name, func(t *testing.T) {
			write := newStore(t)
			snaps := make([]*readSnapshot, 0, 4)
			for gen := range 4 {
				snaps = append(snaps, write(gen))
			}
			for gen, snap := range snaps {
				for _, name := range layoutScalarNames {
					series := seriesByName(t, snap, name)
					assert.Samef(t, noSeriesAggregates, series.seriesAggregates, "%s generation %d", name, gen)
				}
				for _, name := range layoutNonScalarNames {
					series := seriesByName(t, snap, name)
					assert.NotSamef(t, noSeriesAggregates, series.seriesAggregates, "%s generation %d", name, gen)
					if gen > 0 {
						previous := seriesByName(t, snaps[gen-1], name)
						assert.NotSamef(t, previous.seriesAggregates, series.seriesAggregates,
							"%s generation %d shares the aggregates of generation %d", name, gen, gen-1)
					}
				}
			}
		})
	}
}

// TestSeriesAggregatesPublishedValuesUnchanged reads every non-scalar kind from a published
// snapshot before and after the next generation is written: a write must never reach it.
func TestSeriesAggregatesPublishedValuesUnchanged(t *testing.T) {
	type values struct {
		histogram  HistogramPoint
		summary    SummaryPoint
		stateSet   StateSetPoint
		measureSet [2]MeasureSetPoint
	}
	read := func(t *testing.T, snap *readSnapshot) values {
		t.Helper()
		r := &storeReader{snap: snap, raw: true}
		var v values
		var ok [5]bool
		v.histogram, ok[0] = r.Histogram("svc.h", nil)
		v.summary, ok[1] = r.Summary("svc.s", nil)
		v.stateSet, ok[2] = r.StateSet("svc.st", nil)
		v.measureSet[0], ok[3] = r.MeasureSet("svc.msg", nil)
		v.measureSet[1], ok[4] = r.MeasureSet("svc.msc", nil)
		require.Equal(t, [5]bool{true, true, true, true, true}, ok)
		return v
	}

	for name, newStore := range layoutStores() {
		t.Run(name, func(t *testing.T) {
			write := newStore(t)
			write(0)
			published := write(1)
			before := read(t, published)
			latest := read(t, write(2))

			assert.Equal(t, before, read(t, published))
			assert.NotEqual(t, before.histogram, latest.histogram)
			assert.NotEqual(t, before.summary, latest.summary)
			assert.NotEqual(t, before.stateSet, latest.stateSet)
			assert.NotEqual(t, before.measureSet, latest.measureSet)
		})
	}
}

func TestSeriesIdentityHostScopeRefreshReplacesIdentity(t *testing.T) {
	s := NewCollectorStore()
	core := collectorStoreViewForTest(t, s).core
	cc := cycleController(t, s)
	meter := s.Write().SnapshotMeter("svc")
	a1 := HostScope{
		ScopeKey: "a",
		GUID:     "guid-a",
		Hostname: "host-a",
		Labels:   map[string]string{"region": "east"},
	}
	a2 := HostScope{
		ScopeKey: "a",
		GUID:     "guid-a",
		Hostname: "host-a-renamed",
		Labels:   map[string]string{"region": "west"},
	}

	cc.BeginCycle()
	meter.WithHostScope(a1).WithLabels(Label{Key: "id", Value: "1"}).Gauge("m").Observe(1)
	meter.WithHostScope(a1).WithLabels(Label{Key: "id", Value: "2"}).Gauge("m").Observe(1)
	require.NoError(t, cc.CommitCycleSuccess())
	before := s.Read()
	beforeSeries := core.snapshot.Load().series

	// Only id=1 is written, with changed metadata; id=2 is refreshed without a write.
	cc.BeginCycle()
	meter.WithHostScope(a2).WithLabels(Label{Key: "id", Value: "1"}).Gauge("m").Observe(2)
	require.NoError(t, cc.CommitCycleSuccess())
	afterSeries := core.snapshot.Load().series

	// The reader of the earlier snapshot builds its index only now, after the refresh.
	assert.Equal(t, []HostScope{a1}, before.HostScopes())
	assert.Equal(t, []HostScope{a2}, s.Read().HostScopes())
	for key, series := range beforeSeries {
		assert.Equalf(t, a1, series.hostScope, "published series %q", key)
		refreshed := afterSeries[key]
		assert.NotSamef(t, series.seriesIdentity, refreshed.seriesIdentity, "refreshed series %q identity", key)
		assert.Equalf(t, a2, refreshed.hostScope, "refreshed series %q", key)
		assert.Equalf(t, series.key, refreshed.key, "refreshed series %q key", key)
		assert.Equalf(t, series.labels, refreshed.labels, "refreshed series %q labels", key)
	}
}

// TestSeriesIdentityConcurrentScopeRefresh runs readers over published snapshots while commits
// refresh host scope metadata: a published snapshot must never change, so every series of the
// scope in one snapshot keeps one metadata version.
func TestSeriesIdentityConcurrentScopeRefresh(t *testing.T) {
	s := NewCollectorStore()
	core := collectorStoreViewForTest(t, s).core
	cc := cycleController(t, s)
	meter := s.Write().SnapshotMeter("svc")
	scope := func(version int) HostScope {
		return HostScope{
			ScopeKey: "a",
			GUID:     "guid-a",
			Hostname: "host-a-" + strconv.Itoa(version),
			Labels:   map[string]string{"version": strconv.Itoa(version)},
		}
	}
	const series = 16
	write := func(version, first, last int) {
		for i := first; i < last; i++ {
			meter.WithHostScope(scope(version)).WithLabels(Label{Key: "id", Value: strconv.Itoa(i)}).Gauge("m").Observe(1)
		}
	}

	cc.BeginCycle()
	write(0, 0, series)
	require.NoError(t, cc.CommitCycleSuccess())

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan string, 4)
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				snap := core.snapshot.Load()
				var hostname string
				for _, series := range snap.series {
					if hostname == "" {
						hostname = series.hostScope.Hostname
					}
					if series.hostScope.Hostname != hostname || series.hostScope.Labels["version"] != hostname[len("host-a-"):] {
						select {
						case errs <- "a published snapshot mixes host scope versions":
						default:
						}
						return
					}
				}
				_ = (&storeReader{snap: snap}).HostScopes()
			}
		})
	}

	// Each commit writes a few series with the next metadata version; the rest are refreshed.
	for version := 1; version <= 200; version++ {
		cc.BeginCycle()
		first := version % series
		write(version, first, first+1)
		require.NoError(t, cc.CommitCycleSuccess())
	}
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	assert.Equal(t, []HostScope{scope(200)}, s.Read().HostScopes())
}
