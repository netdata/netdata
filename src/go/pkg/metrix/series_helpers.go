// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"maps"
)

// Single-field snapshot gauge sets need only the existing scalar value slot.
// Preserve the measure-set descriptor for resolution and both reader views.
func (d *instrumentDescriptor) inlineMeasureGauge() bool {
	return d.kind == kindMeasureSet && d.mode == modeSnapshot && d.measureSet != nil &&
		d.measureSet.semantics == MeasureSetSemanticsGauge && len(d.measureSet.fields) == 1
}

func (s *committedSeries) measureValues() []SampleValue {
	if s.desc.inlineMeasureGauge() {
		return []SampleValue{s.value}
	}
	return s.measureSetValues
}

func newCommittedSeries(key, name, hostScopeKey string, hostScope HostScope, labels []Label, labelsKey string, desc *instrumentDescriptor) *committedSeries {
	var series *committedSeries
	if desc != nil && !isScalarKind(desc.kind) && !desc.inlineMeasureGauge() {
		block := &seriesWithAggregates{}
		series = &block.series
		series.seriesAggregates = &block.aggregates
	} else {
		series = &committedSeries{seriesAggregates: noSeriesAggregates}
	}
	series.seriesIdentity = &seriesIdentity{
		id:           SeriesID(key),
		hash64:       seriesIDHash(SeriesID(key)),
		key:          key,
		name:         name,
		hostScopeKey: hostScopeKey,
		hostScope:    cloneHostScope(hostScope),
		labels:       append([]Label(nil), labels...),
		labelsKey:    labelsKey,
	}
	series.desc = desc
	series.meta = baseSeriesMeta(desc)
	return series
}

type committedSeriesCloneKind uint8

const (
	committedSeriesCloneFull committedSeriesCloneKind = iota
	committedSeriesCloneHistogramOverwrite
	committedSeriesCloneHistogramMutation
	// committedSeriesCloneSummaryOverwrite skips the quantile slice a summary write replaces.
	committedSeriesCloneSummaryOverwrite
	// Snapshot gauge sets replace the entire point, including unavailable fields.
	committedSeriesCloneGaugeOverwrite
)

func ensureCommitSeriesMutable(old, next *readSnapshot, key string) *committedSeries {
	series, _ := ensureCommitSeriesMutableWithClone(old, next, key, committedSeriesCloneFull)
	return series
}

func ensureCommitSeriesMutableWithClone(old, next *readSnapshot, key string, cloneKind committedSeriesCloneKind) (*committedSeries, *committedSeries) {
	series := next.series[key]
	if series == nil {
		return nil, nil
	}
	if oldSeries, ok := old.series[key]; ok && oldSeries == series {
		series = cloneCommittedSeriesForKind(oldSeries, cloneKind)
		next.series[key] = series
		ensureSeriesMeta(series.desc, &series.meta)
		return series, oldSeries
	}
	ensureSeriesMeta(series.desc, &series.meta)
	return series, nil
}

func getOrCreateCommitSeries(old, next *readSnapshot, key, name, hostScopeKey string, hostScope HostScope, labels []Label, labelsKey string, desc *instrumentDescriptor) *committedSeries {
	return getOrCreateCommitSeriesWithClone(old, next, key, name, hostScopeKey, hostScope, labels, labelsKey, desc, committedSeriesCloneFull)
}

func getOrCreateCommitSeriesWithClone(old, next *readSnapshot, key, name, hostScopeKey string, hostScope HostScope, labels []Label, labelsKey string, desc *instrumentDescriptor, kind committedSeriesCloneKind) *committedSeries {
	series, _ := ensureCommitSeriesMutableWithClone(old, next, key, kind)
	if series != nil {
		return series
	}
	series = newCommittedSeries(key, name, hostScopeKey, hostScope, labels, labelsKey, desc)
	next.series[key] = series
	return series
}

func getOrCreateCommitHistogramSeries(old, next *readSnapshot, key, name, hostScopeKey string, hostScope HostScope, labels []Label, labelsKey string, desc *instrumentDescriptor) *committedSeries {
	series, previous := ensureCommitSeriesMutableWithClone(old, next, key, committedSeriesCloneHistogramOverwrite)
	if series != nil {
		if previous != nil {
			rememberHistogramPreviousFrom(series, previous, desc)
		}
		return series
	}
	series = newCommittedSeries(key, name, hostScopeKey, hostScope, labels, labelsKey, desc)
	next.series[key] = series
	return series
}

// refreshCommittedHostScopes gives every series of a host scope written this cycle that
// scope's metadata. A series created this cycle already carries it, so only series of a
// written scope that is not settled, or whose metadata changed, need the walk over all series;
// otherwise the commit costs O(written scopes).
//
// The walk leaves every series of one scope with the same metadata: a written scope's series
// are refreshed, and series of an unwritten scope keep what the last commit writing it gave
// them all. So the walk can rebuild the settled scopes from the series it visits: it returns
// them for the caller to install once next is published, or nil when no walk was needed.
func (c *storeCore) refreshCommittedHostScopes(
	old, next *readSnapshot,
	scopes map[string]HostScope,
) map[string]HostScope {
	if c.hostScopesSettled(scopes) {
		return nil
	}
	settled := make(map[string]HostScope, len(c.settledHostScopes)+len(scopes))
	for key, series := range next.series {
		scope, written := scopes[series.hostScopeKey]
		if !written {
			if _, ok := settled[series.hostScopeKey]; !ok {
				settled[series.hostScopeKey] = cloneHostScope(series.hostScope)
			}
			continue
		}
		if hostScopeEqual(series.hostScope, scope) {
			continue
		}
		series = ensureCommitSeriesMutable(old, next, key)
		if series == nil {
			continue
		}
		// Published generations share the identity: replace it, never edit it.
		identity := *series.seriesIdentity
		identity.hostScope = cloneHostScope(scope)
		series.seriesIdentity = &identity
	}
	for key, scope := range scopes {
		settled[key] = cloneHostScope(scope)
	}
	return settled
}

// hostScopesSettled reports whether every written scope is settled with its written metadata.
func (c *storeCore) hostScopesSettled(scopes map[string]HostScope) bool {
	for key, scope := range scopes {
		settled, ok := c.settledHostScopes[key]
		if !ok || !hostScopeEqual(settled, scope) {
			return false
		}
	}
	return true
}

func markSeriesSeen(series *committedSeries, successSeq uint64) {
	series.meta.LastSeenSuccessSeq = successSeq
}

// makeSeriesKey joins host scope, metric name, and canonical label key into one stable identity key.
func makeSeriesKey(hostScopeKey, name, labelsKey string) string {
	base := name
	if labelsKey == "" {
		base = name
	} else {
		base = name + "\xfe" + labelsKey
	}
	if hostScopeKey == "" {
		return base
	}
	return hostScopeKey + "\xff" + base
}

func cloneCommittedSeries(s *committedSeries) *committedSeries {
	cp := cloneCommittedSeriesBase(s)
	if len(s.histogramCumulative) > 0 {
		cp.histogramCumulative = append([]SampleValue(nil), s.histogramCumulative...)
	}
	if len(s.histogramPreviousCumulative) > 0 {
		cp.histogramPreviousCumulative = append([]SampleValue(nil), s.histogramPreviousCumulative...)
	}
	return cp
}

func cloneCommittedSeriesForKind(s *committedSeries, kind committedSeriesCloneKind) *committedSeries {
	switch kind {
	case committedSeriesCloneHistogramOverwrite:
		return cloneCommittedSeriesForHistogramOverwrite(s)
	case committedSeriesCloneHistogramMutation:
		return cloneCommittedSeriesForHistogramMutation(s)
	case committedSeriesCloneGaugeOverwrite:
		// The snapshot gauge supplies a complete replacement. Only its identity,
		// descriptor and series metadata carry over from the previous snapshot.
		block := &seriesWithAggregates{series: *s}
		block.series.seriesAggregates = &block.aggregates
		return &block.series
	case committedSeriesCloneSummaryOverwrite:
		return cloneCommittedSeriesBaseWithoutQuantiles(s)
	default:
		return cloneCommittedSeries(s)
	}
}

func cloneCommittedSeriesForHistogramOverwrite(s *committedSeries) *committedSeries {
	if s.desc == nil || s.desc.kind != kindHistogram {
		return cloneCommittedSeries(s)
	}
	cp := cloneCommittedSeriesBase(s)
	if cp.seriesAggregates != noSeriesAggregates {
		cp.histogramCumulative = nil
		cp.histogramPreviousCumulative = nil
	}
	return cp
}

func cloneCommittedSeriesForHistogramMutation(s *committedSeries) *committedSeries {
	if s.desc == nil || s.desc.kind != kindHistogram {
		return cloneCommittedSeries(s)
	}
	cp := cloneCommittedSeriesBase(s)
	if cp.seriesAggregates != noSeriesAggregates {
		if len(s.histogramCumulative) > 0 {
			cp.histogramCumulative = append([]SampleValue(nil), s.histogramCumulative...)
		}
		cp.histogramPreviousCumulative = nil
	}
	return cp
}

func cloneCommittedSeriesBase(s *committedSeries) *committedSeries {
	return cloneCommittedSeriesBaseWith(s, true)
}

// cloneCommittedSeriesBaseWithoutQuantiles clones s for a write that replaces its
// summary quantiles. The published source is never modified.
func cloneCommittedSeriesBaseWithoutQuantiles(s *committedSeries) *committedSeries {
	return cloneCommittedSeriesBaseWith(s, false)
}

// cloneCommittedSeriesBaseWith shares the immutable identity (key, labels, host scope) of s,
// and the read-only noSeriesAggregates when s holds it. The clone owns its aggregate
// block. StateSet maps are immutable after normalization and replaced as a whole.
func cloneCommittedSeriesBaseWith(s *committedSeries, copyQuantiles bool) *committedSeries {
	if s.seriesAggregates == noSeriesAggregates {
		cp := *s
		ensureSeriesMeta(cp.desc, &cp.meta)
		return &cp
	}
	block := &seriesWithAggregates{series: *s, aggregates: *s.seriesAggregates}
	cp := &block.series
	cp.seriesAggregates = &block.aggregates
	ensureSeriesMeta(cp.desc, &cp.meta)
	if len(s.measureSetValues) > 0 {
		cp.measureSetValues = append([]SampleValue(nil), s.measureSetValues...)
	}
	if len(s.measureSetPreviousValues) > 0 {
		cp.measureSetPreviousValues = append([]SampleValue(nil), s.measureSetPreviousValues...)
	}
	switch {
	case !copyQuantiles:
		cp.summaryQuantiles = nil
	case len(s.summaryQuantiles) > 0:
		cp.summaryQuantiles = append([]SampleValue(nil), s.summaryQuantiles...)
	}
	if s.summarySketch != nil {
		cp.summarySketch = s.summarySketch.clone()
	}
	return cp
}

func cloneStateMap(in map[string]bool) map[string]bool {
	if in == nil {
		return nil
	}
	out := make(map[string]bool, len(in))
	maps.Copy(out, in)
	return out
}

func isScalarKind(kind metricKind) bool {
	return kind == kindGauge || kind == kindCounter
}
