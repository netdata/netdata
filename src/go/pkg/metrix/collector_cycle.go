// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"errors"
	"fmt"
	"maps"
)

// BeginCycle opens a new staged frame for collection writes.
func (c *storeCycleController) BeginCycle() {
	c.core.mu.Lock()
	defer c.core.mu.Unlock()

	if c.core.active != nil || c.core.checkMembers != nil {
		panic(errCycleActive)
	}

	c.core.sequence++
	frame := c.core.spareFrame
	c.core.spareFrame = nil
	if frame == nil {
		frame = &cycleFrame{}
	}
	frame.seq = c.core.sequence
	c.core.active = frame
}

// endCycleLocked closes the active frame and keeps it for the next cycle when it is worth reusing.
func (c *storeCore) endCycleLocked(commit bool) {
	for _, member := range c.active.members {
		member.endMembership(commit)
	}
	frame := c.active
	c.active = nil
	if frame.recycle() {
		c.spareFrame = frame
	}
}

// abortWithError republishes the previously committed series as a failed attempt,
// clears the active cycle, and returns err. All staged writes and staged
// registrations from the aborted cycle are discarded (never merged).
func (c *storeCycleController) abortWithError(oldSnap *readSnapshot, err error) error {
	abortSnap := attachCollectorSnapshot(&readSnapshot{
		collectMeta: oldSnap.collectMeta,
		series:      oldSnap.series,
	}, oldSnap)
	if oldSnap.collector != nil {
		abortSnap.collector.measureParentsHint = oldSnap.collector.measureParentsHint
	}
	abortSnap.collectMeta.LastAttemptSeq = c.core.active.seq
	abortSnap.collectMeta.LastAttemptStatus = CollectStatusFailed
	c.core.snapshot.Store(abortSnap)
	c.core.endCycleLocked(false)
	return err
}

// dropStagedNames removes all staged writes and staged registrations for the given set
// of names from the frame in a single pass per staged map, so ambiguous multi-kind names
// are ignored for the cycle without failing the commit - O(touched), not O(dropped*touched).
func (f *cycleFrame) dropStagedNames(names map[string]struct{}) {
	// Deleting entries does not shrink the staging maps.
	f.stagedBeforeDrop = f.stagedCount()
	in := func(name string) bool { _, ok := names[name]; return ok }
	maps.DeleteFunc(f.gauges, func(_ string, s *stagedGauge) bool { return in(s.name) })
	maps.DeleteFunc(f.counters, func(_ string, s *stagedCounter) bool { return in(s.name) })
	maps.DeleteFunc(f.histograms, func(_ string, s *stagedHistogram) bool { return in(s.name) })
	maps.DeleteFunc(f.summaries, func(_ string, s *stagedSummary) bool { return in(s.name) })
	maps.DeleteFunc(f.stateSet, func(_ string, s *stagedStateSet) bool { return in(s.name) })
	maps.DeleteFunc(f.measureSetGauges, func(_ string, s *stagedMeasureSet) bool { return in(s.name) })
	maps.DeleteFunc(f.measureSetCounters, func(_ string, s *stagedMeasureSet) bool { return in(s.name) })
	for name := range names {
		delete(f.pendingInstruments, name)
	}
}

// observedNamesHint sizes the commit's per-name maps: the names the frame can observe,
// at most one per staged write or conflict and at most the registered names.
func (f *cycleFrame) observedNamesHint(registered int) int {
	staged := len(f.gauges) + len(f.counters) + len(f.histograms) + len(f.summaries) + len(f.stateSet) +
		len(f.measureSetGauges) + len(f.measureSetCounters) + len(f.conflicts)
	return min(staged, registered+len(f.pendingInstruments))
}

func (c *storeCore) copySeriesForCommit(series map[string]*committedSeries) map[string]*committedSeries {
	if !c.rebuildSeries && len(series) != 0 {
		return maps.Clone(series)
	}
	next := make(map[string]*committedSeries, len(series))
	maps.Copy(next, series)
	return next
}

// CommitCycleSuccess publishes staged writes into a new committed snapshot.
func (c *storeCycleController) CommitCycleSuccess() error {
	c.core.mu.Lock()
	defer c.core.mu.Unlock()

	if c.core.active == nil {
		panic(errCycleMissing)
	}

	oldSnap := c.core.snapshot.Load()
	if c.core.active.err != nil {
		return c.abortWithError(oldSnap, c.core.active.err)
	}
	if err := validateMembers(c.core.active.members); err != nil {
		return c.abortWithError(oldSnap, err)
	}

	next := &readSnapshot{collectMeta: oldSnap.collectMeta}
	next.collectMeta.LastSuccessSeq++
	next.collectMeta.LastAttemptSeq = c.core.active.seq
	next.collectMeta.LastAttemptStatus = CollectStatusSuccess

	if index := c.core.matchingScalarIndex(oldSnap); index != nil {
		c.core.applyIndexedScalars(next, index)
	} else if err := c.applyStagedWrites(oldSnap, next); err != nil {
		return c.abortWithError(oldSnap, err)
	}
	c.core.endCycleLocked(true)
	c.core.snapshot.Store(next)
	return nil
}

func (c *storeCycleController) applyStagedWrites(oldSnap, next *readSnapshot) error {
	// Reconcile this cycle's observed descriptors against the committed registry
	// before publishing anything. Two incompatible kinds observed for one name in
	// the same cycle is unresolvable and fails the whole commit; because no committed
	// state has been mutated yet, that failure is transactional.
	resolution := c.core.resolveObservedDescriptors()
	if resolution.failErr != nil {
		return resolution.failErr
	}
	successSeq := next.collectMeta.LastSuccessSeq
	next.series = c.core.copySeriesForCommit(oldSnap.series)
	commitHostScopes := make(map[string]HostScope)

	// Apply supersessions: a name whose committed kind was not observed this cycle is
	// replaced by the newly observed kind. Drop its carried-forward series and its
	// committed descriptor so the staged loops create fresh series for the new kind
	// (rather than mutating a series that still carries the old descriptor). One pass over
	// next.series regardless of how many names supersede - O(live), not O(superseded*live).
	if len(resolution.supersede) > 0 {
		supersedeSet := make(map[string]struct{}, len(resolution.supersede))
		for _, name := range resolution.supersede {
			supersedeSet[name] = struct{}{}
			delete(c.core.instruments, name)
			// Keep instrumentZeroSince a subset of instruments: if the new kind's series does
			// not survive this commit (e.g. maxSeries-evicted before canonicalization), the
			// name never re-enters instruments, so the sweep would never revisit and clear a
			// leftover idle stamp.
			delete(c.core.instrumentZeroSince, name)
		}
		maps.DeleteFunc(next.series, func(_ string, series *committedSeries) bool {
			_, ok := supersedeSet[series.name]
			return ok
		})
	}

	// Drop ambiguous multi-kind names: remove their staged writes and staged registration
	// so they are ignored this cycle (prior committed series carry forward untouched). One
	// pass per staged map - O(touched), not O(dropped*touched).
	if len(resolution.drop) > 0 {
		dropSet := make(map[string]struct{}, len(resolution.drop))
		for _, name := range resolution.drop {
			dropSet[name] = struct{}{}
		}
		c.core.active.dropStagedNames(dropSet)
	}

	for key, staged := range c.core.active.gauges {
		commitHostScopes[staged.hostScopeKey] = staged.hostScope
		series := getOrCreateCommitSeries(oldSnap, next, key, staged.name, staged.hostScopeKey, staged.hostScope, staged.labels, staged.labelsKey, staged.desc)
		series.value = staged.value
		markSeriesSeen(series, successSeq)
	}

	for key, staged := range c.core.active.counters {
		commitHostScopes[staged.hostScopeKey] = staged.hostScope
		series := getOrCreateCommitSeries(oldSnap, next, key, staged.name, staged.hostScopeKey, staged.hostScope, staged.labels, staged.labelsKey, staged.desc)

		setCounterTotal(series, staged.current, c.core.active.seq)
		markSeriesSeen(series, successSeq)
	}

	for key, staged := range c.core.active.histograms {
		commitHostScopes[staged.hostScopeKey] = staged.hostScope
		// The canonical descriptor already carries concrete bounds (the resolver reduces a
		// nil-bounds observation to its observed bounds), and the resolver groups a name's
		// writes by effective bounds, so every staged write of an accepted name shares the
		// canonical bounds - no per-series schema capture or drift check is needed here.
		series := getOrCreateCommitHistogramSeries(oldSnap, next, key, staged.name, staged.hostScopeKey, staged.hostScope, staged.labels, staged.labelsKey, staged.desc)
		series.ownAggregates()
		series.histogramCount = staged.count
		series.histogramSum = staged.sum
		series.histogramCumulative = append(series.histogramCumulative[:0], staged.cumulative...)
		series.histogramCurrentSeq = c.core.active.seq
		markSeriesSeen(series, successSeq)
	}

	for key, staged := range c.core.active.summaries {
		commitHostScopes[staged.hostScopeKey] = staged.hostScope
		series := getOrCreateCommitSeries(oldSnap, next, key, staged.name, staged.hostScopeKey, staged.hostScope, staged.labels, staged.labelsKey, staged.desc)
		series.ownAggregates()

		if staged.desc.mode == modeStateful && len(staged.desc.summaryQuantiles()) > 0 {
			if staged.sketch != nil {
				staged.quantileValues = staged.sketch.quantiles(staged.desc.summaryQuantiles())
			} else {
				// Defensive fallback for malformed staged state.
				staged.quantileValues = nanSummaryQuantiles(staged.desc.summaryQuantiles())
			}
		}

		rememberSummaryPrevious(series, staged.desc)
		series.summaryCount = staged.count
		series.summarySum = staged.sum
		if len(staged.quantileValues) > 0 {
			series.summaryQuantiles = append(series.summaryQuantiles[:0], staged.quantileValues...)
		} else {
			series.summaryQuantiles = nil
		}
		series.summaryCurrentSeq = c.core.active.seq
		if staged.sketch != nil && series.desc != nil && series.desc.window == WindowCumulative {
			series.summarySketch = staged.sketch.clone()
		} else {
			series.summarySketch = nil
		}
		markSeriesSeen(series, successSeq)
	}

	for key, staged := range c.core.active.stateSet {
		commitHostScopes[staged.hostScopeKey] = staged.hostScope
		series := getOrCreateCommitSeries(oldSnap, next, key, staged.name, staged.hostScopeKey, staged.hostScope, staged.labels, staged.labelsKey, staged.desc)
		series.ownAggregates()
		series.stateSetValues = staged.states
		markSeriesSeen(series, successSeq)
	}

	for key, staged := range c.core.active.measureSetGauges {
		commitHostScopes[staged.hostScopeKey] = staged.hostScope
		kind := committedSeriesCloneFull
		if staged.desc.mode == modeSnapshot {
			kind = committedSeriesCloneGaugeOverwrite
		}
		series := getOrCreateCommitSeriesWithClone(oldSnap, next, key, staged.name, staged.hostScopeKey, staged.hostScope, staged.labels, staged.labelsKey, staged.desc, kind)
		series.ownAggregates()
		if kind == committedSeriesCloneGaugeOverwrite {
			// Staging already copied the caller's point. Transfer that private slice.
			series.measureSetValues, staged.values = staged.values, nil
		} else {
			series.measureSetValues = append(series.measureSetValues[:0], staged.values...)
		}
		markSeriesSeen(series, successSeq)
	}

	for key, staged := range c.core.active.measureSetCounters {
		commitHostScopes[staged.hostScopeKey] = staged.hostScope
		series := getOrCreateCommitSeries(oldSnap, next, key, staged.name, staged.hostScopeKey, staged.hostScope, staged.labels, staged.labelsKey, staged.desc)
		series.ownAggregates()

		if series.desc != nil && series.desc.kind == kindMeasureSet && series.desc.measureSet != nil && series.desc.measureSet.semantics == MeasureSetSemanticsCounter && series.measureSetCurrentSeq > 0 {
			series.measureSetPreviousValues = append(series.measureSetPreviousValues[:0], series.measureSetValues...)
			series.measureSetPreviousSeq = series.measureSetCurrentSeq
			series.measureSetHasPrev = true
		} else {
			series.measureSetPreviousValues = nil
			series.measureSetPreviousSeq = 0
			series.measureSetHasPrev = false
		}

		series.measureSetValues = append(series.measureSetValues[:0], staged.values...)
		series.measureSetCurrentSeq = c.core.active.seq
		markSeriesSeen(series, successSeq)
	}

	settledHostScopes := c.core.refreshCommittedHostScopes(oldSnap, next, commitHostScopes)
	beforeRetention := len(next.series)
	applyCollectorRetention(next.series, c.core.retention, successSeq)

	// Canonicalize the published snapshot in one pass, after retention: every surviving
	// series of a name observed this cycle gets the single canonical descriptor, and the
	// registry is set to match. This is the sole place descriptors are canonicalized, so
	// instruments[name], every series.desc (including carried, unobserved series of an
	// observed name), and the reader all agree regardless of label or iteration order.
	// Running after retention means an evicted-this-cycle name leaves no orphan entry.
	// Names with only carried series keep their committed entry; a defensive fill covers
	// any surviving series whose name somehow lacks one.
	// liveNames is collected here (folded into the existing scan) and consumed by the
	// descriptor-universe sweep below, so the sweep needs no separate pass over next.series.
	liveNames := make(map[string]struct{}, len(c.core.instruments))
	// settledDescs holds the descriptors whose name work is done: the name is live, and a
	// series holding the descriptor already has the one its name publishes. The per-name work
	// therefore runs once per descriptor; every other series costs one pointer-keyed lookup.
	// This relies on a descriptor belonging to one name: desc.name is set when a descriptor is
	// built, copies and merges keep it, and a series of name N is only ever given a descriptor
	// of name N (its staged desc, canonicalFor(N), or instruments[N]).
	settledDescs := c.core.settledDescs
	if settledDescs == nil {
		settledDescs = make(map[*instrumentDescriptor]struct{}, len(c.core.instruments))
		c.core.settledDescs = settledDescs
	}
	// Deferred so a pass that does not finish cannot leave descriptors settled for the next commit.
	defer clear(settledDescs)
	// Count only MeasureSets. Repeated scalar, histogram and summary rows
	// cannot save any space in the projection's field descriptors.
	var parents, repeats int
	for key, series := range next.series {
		if _, ok := settledDescs[series.desc]; ok {
			if series.desc.kind == kindMeasureSet {
				repeats++
			}
			continue
		}
		if series.desc != nil && series.desc.kind == kindMeasureSet {
			parents++
		}
		liveNames[series.name] = struct{}{}
		canonical, ok := resolution.canonicalFor(series.name)
		if !ok {
			if _, exists := c.core.instruments[series.name]; !exists {
				c.core.instruments[series.name] = series.desc
			}
			if series.desc != nil {
				settledDescs[series.desc] = struct{}{}
			}
			continue
		}
		// Only a series whose descriptor actually changes is cloned. With a no-op merge
		// canonical == the committed descriptor, so unchanged retained series are skipped:
		// the clone/allocation work stays O(touched), not O(retained).
		if series.desc != canonical {
			ensureCommitSeriesMutable(oldSnap, next, key).desc = canonical
		}
		if c.core.instruments[series.name] != canonical {
			c.core.instruments[series.name] = canonical
		}
		if canonical != nil {
			settledDescs[canonical] = struct{}{}
		}
	}

	// Bound descriptor growth: evict descriptors whose series are gone and whose grace has
	// elapsed. Runs after canonicalization so the live-name set is final.
	next.collectMeta.EvictedDescriptors += c.core.sweepDescriptorUniverse(liveNames, successSeq)
	next.collectMeta.DroppedNames += uint64(len(resolution.drop))

	c.core.rebuildSeries = len(next.series) < beforeRetention || len(resolution.supersede) > 0
	attachCollectorSnapshot(next, oldSnap)
	// With up to three rows per name, building a lookup cost more time
	// than descriptor sharing saved in cold projection benchmarks. A merge
	// can undercount repeats, so use this only as a sizing hint.
	if repeats > 2*parents {
		next.collector.measureParentsHint = parents
	}
	if settledHostScopes != nil {
		c.core.settledHostScopes = settledHostScopes
	}
	return nil
}

func rememberHistogramPreviousFrom(series, previous *committedSeries, nextDesc *instrumentDescriptor) {
	series.ownAggregates()
	if previous != nil &&
		previous.desc != nil &&
		previous.desc.kind == kindHistogram &&
		previous.histogramCurrentSeq > 0 &&
		seriesAuthoritiesCompatible(previous.desc, nextDesc) {
		series.histogramPreviousCount = previous.histogramCount
		series.histogramPreviousSum = previous.histogramSum
		series.histogramPreviousCumulative = previous.histogramCumulative
		series.histogramPreviousSeq = previous.histogramCurrentSeq
		series.histogramHasPrev = true
		return
	}

	series.histogramPreviousCount = 0
	series.histogramPreviousSum = 0
	series.histogramPreviousCumulative = nil
	series.histogramPreviousSeq = 0
	series.histogramHasPrev = false
}

func rememberSummaryPrevious(series *committedSeries, nextDesc *instrumentDescriptor) {
	series.ownAggregates()
	if series.desc != nil &&
		series.desc.kind == kindSummary &&
		series.summaryCurrentSeq > 0 &&
		seriesAuthoritiesCompatible(series.desc, nextDesc) {
		series.summaryPreviousCount = series.summaryCount
		series.summaryPreviousSum = series.summarySum
		series.summaryPreviousSeq = series.summaryCurrentSeq
		series.summaryHasPrev = true
		return
	}

	series.summaryPreviousCount = 0
	series.summaryPreviousSum = 0
	series.summaryPreviousSeq = 0
	series.summaryHasPrev = false
}

// AbortCycle discards staged writes and publishes metadata-only failed-attempt status.
func (c *storeCycleController) AbortCycle() {
	c.core.mu.Lock()
	defer c.core.mu.Unlock()

	if c.core.active == nil {
		panic(errCycleMissing)
	}

	c.abortWithError(c.core.snapshot.Load(), nil)
}

func (c *storeCore) prepareHostScopeForWriteLocked(scope HostScope) (HostScope, bool) {
	scope = mustNormalizeHostScope(scope)
	if c.active == nil {
		return scope, true
	}
	// The common case, a scope already staged this cycle, is resolved here without a call.
	if existing, ok := c.active.hostScopes[scope.ScopeKey]; ok && hostScopeEqual(existing, scope) {
		return existing, true
	}
	return c.stageHostScopeLocked(scope)
}

// stageHostScopeLocked is prepareHostScopeForWriteLocked for an already normalized scope and
// an active cycle.
func (c *storeCore) stageHostScopeLocked(scope HostScope) (HostScope, bool) {
	if existing, ok := c.active.hostScopes[scope.ScopeKey]; ok {
		if hostScopeEqual(existing, scope) {
			return existing, true
		}
		c.recordCycleErrorLocked(fmt.Errorf("%w: scope_key=%q", ErrHostScopeConflict, scope.ScopeKey))
		return scope, false
	}
	stageEntry(&c.active.hostScopes, scope.ScopeKey, cloneHostScope(scope))
	return scope, true
}

func (c *storeCore) recordCycleErrorLocked(err error) {
	if err == nil || c.active == nil {
		return
	}
	c.active.err = errors.Join(c.active.err, err)
}
