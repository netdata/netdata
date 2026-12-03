// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func TestSeriesIdentitySharedAcrossGenerations(t *testing.T) {
	tests := map[string]struct {
		// write commits one generation of each series named in names.
		write func(t *testing.T, gen int) *readSnapshot
		names []string
	}{
		"collector store": {
			write: func() func(t *testing.T, gen int) *readSnapshot {
				s := NewCollectorStore()
				core := collectorStoreViewForTest(t, s).core
				cc := cycleController(t, s)
				meter := s.Write().StatefulMeter("svc")
				// A unit-declaring handle cached before the name commits: writing it later
				// changes the canonical descriptor, which clones the retained series too.
				cc.BeginCycle()
				gBytes := meter.WithLabels(Label{Key: "id", Value: "2"}).Gauge("g", WithUnit("bytes"))
				cc.AbortCycle()
				return func(t *testing.T, gen int) *readSnapshot {
					cc.BeginCycle()
					meter.Gauge("g").Set(SampleValue(gen))
					meter.Counter("c").Add(1)
					meter.Histogram("h", WithHistogramBounds(1, 2)).Observe(1)
					meter.Summary("s", WithSummaryQuantiles(0.5)).Observe(1)
					meter.StateSet("st", WithStateSetStates("a", "b")).Enable("a")
					meter.MeasureSetGauge("msg", WithMeasureSetFields(MeasureFieldSpec{Name: "f"})).SetField("f", 1)
					meter.MeasureSetCounter("msc", WithMeasureSetFields(MeasureFieldSpec{Name: "f"})).AddField("f", 1)
					if gen == 2 {
						gBytes.Set(1)
					}
					require.NoError(t, cc.CommitCycleSuccess())
					return core.snapshot.Load()
				}
			}(),
			names: []string{"svc.g", "svc.c", "svc.h", "svc.s", "svc.st", "svc.msg", "svc.msc"},
		},
		"runtime store": {
			write: func() func(t *testing.T, gen int) *readSnapshot {
				s := NewRuntimeStore()
				core := s.(*runtimeStoreView).core
				meter := s.Write().StatefulMeter("svc")
				return func(_ *testing.T, gen int) *readSnapshot {
					meter.Gauge("g").Set(SampleValue(gen))
					meter.Counter("c").Add(1)
					meter.Histogram("h", WithHistogramBounds(1, 2)).Observe(1)
					meter.Summary("s", WithSummaryQuantiles(0.5)).Observe(1)
					meter.StateSet("st", WithStateSetStates("a", "b")).Enable("a")
					meter.MeasureSetGauge("msg", WithMeasureSetFields(MeasureFieldSpec{Name: "f"})).SetField("f", 1)
					meter.MeasureSetCounter("msc", WithMeasureSetFields(MeasureFieldSpec{Name: "f"})).AddField("f", 1)
					return core.snapshot.Load()
				}
			}(),
			names: []string{"svc.g", "svc.c", "svc.h", "svc.s", "svc.st", "svc.msg", "svc.msc"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			snaps := make([]*readSnapshot, 0, 4)
			for gen := range 4 {
				snaps = append(snaps, tc.write(t, gen))
			}
			for _, name := range tc.names {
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
