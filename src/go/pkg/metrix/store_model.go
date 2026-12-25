// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"maps"
	"sync"
	"sync/atomic"
	"weak"
)

// seriesIdentity is what names a series and places it on a host. It is immutable after
// publish, so every committed generation of a series shares one identity; a host scope
// refresh gives the series a new identity rather than editing the shared one.
type seriesIdentity struct {
	id     SeriesID
	hash64 uint64
	key    string
	name   string
	// hostScope partitions otherwise-identical series.
	hostScopeKey string
	hostScope    HostScope
	labels       []Label
	labelsKey    string
}

type committedSeries struct {
	// seriesIdentity is never nil.
	*seriesIdentity
	// seriesAggregates is never nil; see noSeriesAggregates.
	*seriesAggregates
	desc  *instrumentDescriptor
	value SampleValue // last committed sample value
	// Internal runtime clock (unix nanos) used only by runtime retention.
	runtimeLastSeenUnixNano int64

	// Counter two-sample state (used by Delta()).
	counterCurrent     SampleValue
	counterPrevious    SampleValue
	counterCurrentSeq  uint64
	counterPreviousSeq uint64
	counterHasPrev     bool
	// counterNoResetFallback makes Delta() unavailable on decreases for
	// counter-shaped series where a decrease can be a valid signed observation,
	// not necessarily a reset.
	counterNoResetFallback bool

	meta SeriesMeta
}

// seriesAggregates is the committed state of the non-scalar kinds. Gauge and counter series
// never write it, so a commit that clones one copies only the scalar part of the series.
type seriesAggregates struct {
	// Histogram current sample (used by Histogram()).
	histogramCount      SampleValue
	histogramSum        SampleValue
	histogramCumulative []SampleValue
	// Histogram two-sample state (used by flattened histogram Delta()).
	histogramPreviousCount      SampleValue
	histogramPreviousSum        SampleValue
	histogramPreviousCumulative []SampleValue
	histogramHasPrev            bool
	histogramCurrentSeq         uint64
	histogramPreviousSeq        uint64

	// Summary current sample (used by Summary()).
	summaryCount     SampleValue
	summarySum       SampleValue
	summaryQuantiles []SampleValue
	summarySketch    *summaryQuantileSketch // cumulative stateful quantile estimator
	// Summary two-sample state (used by flattened summary Delta()).
	summaryPreviousCount SampleValue
	summaryPreviousSum   SampleValue
	summaryHasPrev       bool
	summaryCurrentSeq    uint64
	summaryPreviousSeq   uint64

	// StateSet current sample (used by StateSet()).
	stateSetValues map[string]bool

	// MeasureSet current sample (used by MeasureSet()).
	measureSetValues         []SampleValue
	measureSetPreviousValues []SampleValue
	measureSetHasPrev        bool
	measureSetCurrentSeq     uint64
	measureSetPreviousSeq    uint64
}

// noSeriesAggregates is shared read-only by scalars and single-field snapshot
// gauge sets. Writers that need aggregate storage call ownAggregates first.
var noSeriesAggregates = &seriesAggregates{}

// seriesWithAggregates lets a series and its private aggregates share one allocation.
type seriesWithAggregates struct {
	series     committedSeries
	aggregates seriesAggregates
}

// ownAggregates gives s private non-scalar state before a write to it. A series that already
// owns aggregates keeps them: a clone owns a copy of its source's (see cloneCommittedSeriesBaseWith).
func (s *committedSeries) ownAggregates() {
	if s.seriesAggregates == noSeriesAggregates {
		s.seriesAggregates = &seriesAggregates{}
	}
}

type readSnapshot struct {
	collectMeta CollectMeta
	series      map[string]*committedSeries // key => series
	// index is non-nil when a complete immutable index was built with this
	// snapshot. Collector canonical snapshots build it lazily through collector.
	index     *snapshotSeriesIndex
	collector *collectorSnapshotState
	// runtimeBase links runtime snapshots in overlay mode (nil for materialized snapshots).
	runtimeBase *readSnapshot
	// runtimeDepth tracks overlay chain depth for runtime compaction heuristics.
	runtimeDepth int
	// runtimeOne holds a runtime overlay's only series, keyed by runtimeOneKey, so a
	// single write publishes no map. series is nil while it is set.
	runtimeOneKey string
	runtimeOne    *committedSeries
}

// ownSeries returns the series this snapshot itself holds for key, excluding its base.
func (s *readSnapshot) ownSeries(key string) (*committedSeries, bool) {
	if s.runtimeOne != nil {
		if s.runtimeOneKey == key {
			return s.runtimeOne, true
		}
		return nil, false
	}
	series, ok := s.series[key]
	return series, ok
}

// putOwnSeries stores series under key, keeping a single-series overlay inline.
func (s *readSnapshot) putOwnSeries(key string, series *committedSeries) {
	switch {
	case s.series != nil:
		s.series[key] = series
	case s.runtimeOne == nil || s.runtimeOneKey == key:
		s.runtimeOneKey, s.runtimeOne = key, series
	default:
		s.series = map[string]*committedSeries{s.runtimeOneKey: s.runtimeOne, key: series}
		s.runtimeOneKey, s.runtimeOne = "", nil
	}
}

func (s *readSnapshot) copyOwnSeries(dst map[string]*committedSeries) {
	if s.runtimeOne != nil {
		dst[s.runtimeOneKey] = s.runtimeOne
		return
	}
	maps.Copy(dst, s.series)
}

type collectorSnapshotState struct {
	index     retryableLazyPointer[snapshotSeriesIndex]
	flattened retryableLazyPointer[readSnapshot]
	// scalarOrderHint is the replaced snapshot's scalar index order (see
	// attachCollectorSnapshot). It is set before publish; afterwards only the index build
	// reads and clears it, under index.mu.
	scalarOrderHint []*committedSeries
	// exactOrder holds this snapshot's own fresh default-scope scalars when
	// commit already proved their order. The first index build takes it.
	exactOrder []*committedSeries
	// A strong hint here would pin all synthetic children until the next flattened read.
	flatOrderHint weak.Pointer[snapshotSeriesIndex]
	// Canonicalization observed enough repeated MeasureSets to justify
	// building a field lookup if a consumer requests flattening.
	measureParentsHint int
}

type cycleFrame struct {
	members            []cycleMember
	seq                uint64
	err                error
	hostScopes         map[string]HostScope
	gauges             map[string]*stagedGauge
	counters           map[string]*stagedCounter
	histograms         map[string]*stagedHistogram
	summaries          map[string]*stagedSummary
	stateSet           map[string]*stagedStateSet
	measureSetGauges   map[string]*stagedMeasureSet
	measureSetCounters map[string]*stagedMeasureSet
	// pendingInstruments holds the descriptors registered during this cycle, grouped
	// per name. A name may carry several mutually-incompatible authorities in one
	// cycle (e.g. a kind that supersedes the committed one), so each name maps to a
	// list of authority representatives. They drive registration dedup within the
	// cycle and are discarded when it ends; they are NOT merged into the committed
	// registry (only observed series install a committed descriptor, see
	// CommitCycleSuccess).
	pendingInstruments map[string][]*instrumentDescriptor
	// conflicts records same-key writes whose authority is INCOMPATIBLE with the staged entry
	// (a different kind/mode/schema, or a conflicting declaration). A compatible same-key write
	// is instead merged into the staged entry's running-canonical descriptor and never recorded
	// here. Commit-time resolution folds these in so the name fails or drops rather than silently
	// keeping one arbitrary authority. Deduped by full descriptor identity (key, authority
	// fingerprint, declaration fingerprint) via recordedConflict, so many handles or samples that
	// share a full descriptor record once (evidence stays O(distinct full descriptors), not
	// O(handles)/O(samples)), while each distinct authority OR declaration is recorded.
	conflicts []stagedDescConflict
	// recordedConflict buckets recorded conflict evidence by full descriptor identity (series key,
	// authority fingerprint, declaration fingerprint) for O(1) dedup. Each bucket holds the evidence
	// descriptors for that identity - normally one; more than one only on a fingerprint collision,
	// which verify-on-hit (descriptorsFullyEqual, or effective-bounds plus declaration compare for
	// histograms) resolves so distinct descriptors are never silently merged. Lazily allocated.
	recordedConflict map[sameKeyConflictID][]*instrumentDescriptor

	// gaugeSlab and counterSlab hold the staged scalar entries the gauges and counters maps
	// point to. Like the maps, they are reused by the next cycle (see recycle).
	gaugeSlab   stagedSlab[stagedGauge]
	counterSlab stagedSlab[stagedCounter]
	// stagedBeforeDrop records the entry count before commit deletes ambiguous names.
	stagedBeforeDrop int
	// peakStaged is the most entries one cycle staged since the frame was allocated.
	peakStaged int
}

const (
	// Go maps retain their capacity after clearing. Discard a frame when a cycle stages
	// less than 1/frameShrinkRatio of its peak entry count.
	frameShrinkRatio = 4
	// frameShrinkMinPeak exempts small frames: at fewer than 1024 staged entries the retained
	// capacity is a few hundred KB at most, cheaper to keep than to regrow.
	frameShrinkMinPeak = 1024
)

func (f *cycleFrame) stagedCount() int {
	return f.gaugeSlab.len() + f.counterSlab.len() + len(f.histograms) + len(f.summaries) + len(f.stateSet) +
		len(f.measureSetGauges) + len(f.measureSetCounters)
}

// recycle empties the frame for the next cycle, keeping its maps' and slabs' capacity, and
// reports whether the frame should be reused. A frame sized by a past burst is not reused.
func (f *cycleFrame) recycle() bool {
	clear(f.members)
	f.members = f.members[:0]
	staged := max(f.stagedBeforeDrop, f.stagedCount())
	f.peakStaged = max(f.peakStaged, staged)

	// Zero the slabs even when the frame is dropped: a boundSeries may still point into them.
	f.gaugeSlab.reset()
	f.counterSlab.reset()
	if f.peakStaged >= frameShrinkMinPeak && staged*frameShrinkRatio < f.peakStaged {
		return false
	}

	f.seq = 0
	f.err = nil
	f.stagedBeforeDrop = 0
	clear(f.hostScopes)
	clear(f.gauges)
	clear(f.counters)
	clear(f.histograms)
	clear(f.summaries)
	clear(f.stateSet)
	clear(f.measureSetGauges)
	clear(f.measureSetCounters)
	// Registrations and same-key conflicts are rare; their storage is not kept.
	f.pendingInstruments = nil
	f.conflicts = nil
	f.recordedConflict = nil
	return true
}

const (
	stagedSlabFirstChunk = 16
	stagedSlabMaxChunk   = 256
)

// stagedSlab hands out zeroed entries from chunks that are never reallocated, so an entry's
// address is stable for the cycle. Chunk sizes double from stagedSlabFirstChunk to
// stagedSlabMaxChunk, so a small store keeps a small slab.
type stagedSlab[T any] struct {
	chunks [][]T
	chunk  int // chunk next hands out from
	used   int // entries handed out from chunks[chunk]
	total  int // entries handed out since the last reset
}

func (s *stagedSlab[T]) next() *T {
	if s.chunk < len(s.chunks) && s.used == len(s.chunks[s.chunk]) {
		s.chunk, s.used = s.chunk+1, 0
	}
	if s.chunk == len(s.chunks) {
		size := stagedSlabFirstChunk
		if n := len(s.chunks); n > 0 {
			size = min(2*len(s.chunks[n-1]), stagedSlabMaxChunk)
		}
		s.chunks = append(s.chunks, make([]T, size))
	}
	entry := &s.chunks[s.chunk][s.used]
	s.used++
	s.total++
	return entry
}

func (s *stagedSlab[T]) len() int {
	return s.total
}

// reset zeroes the handed-out entries, so they reference nothing, and makes them available again.
func (s *stagedSlab[T]) reset() {
	for _, chunk := range s.chunks[:s.chunk] {
		clear(chunk)
	}
	if s.chunk < len(s.chunks) {
		clear(s.chunks[s.chunk][:s.used])
	}
	s.chunk, s.used, s.total = 0, 0, 0
}

// boundSeries remembers, for a gauge or counter handle written without call-site labels, what
// each such write resolves to: the handle's labels and series key, and the entry the handle
// staged in the current cycle. The store mutex guards it.
//
// entry is valid while seq is the active cycle's sequence (sequences start at 1, so the zero
// value never matches) and entry.desc is the handle's descriptor; a compatible same-key write
// by another handle merges a new descriptor into the entry, which sends this handle back
// through reconciliation. A staged entry is never replaced in its frame map, and is removed only
// by the commit that ends its cycle, so a valid entry is the key's entry.
//
// A stale entry pointer keeps its slab chunk (at most stagedSlabMaxChunk zeroed entries) alive
// after the frame is dropped, until the handle stages a new entry or is garbage collected.
// Handles that never write again (for example vec children of label values that disappeared)
// can together keep up to the whole dropped slab, so the shrink rule frees a burst's slab only
// as far as the burst's handles write again or are released.
type boundSeries[T any] struct {
	resolved  bool
	labels    []Label
	labelsKey string
	key       string
	seq       uint64
	entry     *T
}

// prepare resolves the handle's labels and series key on its first write and stages its host
// scope in the active cycle. Handle scopes are normalized when the handle is created.
func (b *boundSeries[T]) prepare(
	c *storeCore,
	desc *instrumentDescriptor,
	scope HostScope,
	sets []LabelSet,
) (HostScope, bool) {
	if !b.resolved {
		labels, labelsKey, err := labelsFromSet(sets, c)
		if err != nil {
			panic(err)
		}
		b.labels, b.labelsKey = labels, labelsKey
		b.key = makeSeriesKey(scope.ScopeKey, desc.name, labelsKey)
		b.resolved = true
	}
	return c.stageHostScopeLocked(scope)
}

// stageEntry stores v in a frame map, creating the map on the kind's first write so a
// cycle allocates only the maps it uses.
func stageEntry[V any](m *map[string]V, key string, v V) {
	if *m == nil {
		*m = make(map[string]V)
	}
	(*m)[key] = v
}

type storeCore struct {
	mu sync.RWMutex

	sequence     uint64
	active       *cycleFrame
	checkMembers []cycleMember // non-nil only during Check, mutually exclusive with active
	// spareFrame is the last cycle's emptied frame, reused by the next BeginCycle.
	spareFrame  *cycleFrame
	instruments map[string]*instrumentDescriptor // metric name => descriptor (mode/kind locked)
	// instrumentZeroSince records, per name, the successful-commit seq at which the name
	// last went idle (no live series). The descriptor-universe sweep uses it to age idle
	// descriptors out of instruments after descriptorGraceCycles. Lazily allocated; a name
	// with a live series has no entry.
	instrumentZeroSince map[string]uint64
	retention           collectorRetentionPolicy
	// settledHostScopes maps a host scope key to the metadata every committed series of that
	// scope holds. It lists the scopes of the series live at the last commit that walked all
	// series (see refreshCommittedHostScopes) plus the scopes that commit wrote: it is replaced,
	// never extended, so it is bounded by the store's scopes at that commit.
	settledHostScopes map[string]HostScope
	// settledDescs is the canonical pass's descriptor set, kept between commits so a commit
	// does not allocate it. It is empty outside CommitCycleSuccess.
	settledDescs map[*instrumentDescriptor]struct{}
	// A clone can carry spare map capacity indefinitely. Rebuild once after a commit
	// deletes entries. Aborts leave both the map and this decision unchanged.
	rebuildSeries bool

	snapshot atomic.Pointer[readSnapshot] // atomically swapped immutable read view
}

type collectorRetentionPolicy struct {
	expireAfterSuccessCycles uint64
	maxSeries                int
	// descriptorGraceCycles is how many successful commits a descriptor is kept in
	// instruments after its last series is evicted, before the descriptor-universe
	// sweep removes it. Defaults to expireAfterSuccessCycles (see NewCollectorStore).
	descriptorGraceCycles uint64
}

const (
	defaultCollectorExpireAfterSuccessCycles uint64 = 10
	defaultCollectorMaxSeries                       = 0 // disabled
)

type storeView struct {
	core *storeCore
}

type managedStore struct {
	core *storeCore
}

type storeCycleController struct {
	core *storeCore
}
