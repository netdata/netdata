// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

// matchingScalarIndex proves that every committed series is written again with
// its canonical descriptor. Check before allocating or changing any state, so
// even a mismatch on the last key can use ordinary descriptor resolution.
func (c *storeCore) matchingScalarIndex(old *readSnapshot) *snapshotSeriesIndex {
	f := c.active
	n := len(old.series)
	if n == 0 || len(f.gauges)+len(f.counters) != n || f.stagedCount() != n ||
		len(f.pendingInstruments) != 0 || len(f.conflicts) != 0 ||
		len(f.hostScopes) != 1 || !c.hostScopesSettled(f.hostScopes) {
		return nil
	}
	index := old.collector.index.value.Load()
	if index == nil || len(index.scalars) != n || !index.hasDefaultScope || len(index.byScope) != 0 {
		return nil
	}
	// The index contains distinct keys. Matching all n accounts for every
	// staged write, including its kind, even if the cardinality stayed fixed.
	for _, s := range index.scalars {
		if s.desc.kind == kindGauge {
			if w := f.gauges[s.key]; w == nil || w.desc != s.desc {
				return nil
			}
		} else {
			if w := f.counters[s.key]; w == nil || w.desc != s.desc {
				return nil
			}
		}
	}
	return index
}

// All series are fresh, the scope is unchanged and the previous set already
// fit the store's fixed cap. Build immutable copies directly in index order.
func (c *storeCore) applyIndexedScalars(next *readSnapshot, index *snapshotSeriesIndex) {
	f := c.active
	seq := next.collectMeta.LastSuccessSeq
	next.series = make(map[string]*committedSeries, len(index.scalars))
	ordered := make([]*committedSeries, len(index.scalars))
	for i, previous := range index.scalars {
		s := cloneCommittedSeriesBase(previous)
		if s.desc.kind == kindGauge {
			s.value = f.gauges[s.key].value
		} else {
			setCounterTotal(s, f.counters[s.key].current, f.seq)
		}
		markSeriesSeen(s, seq)
		next.series[s.key] = s
		ordered[i] = s
	}

	// Registered but unwritten names still age on this successful commit.
	names := index.defaultScope.names
	if len(c.instruments) != len(names) || len(c.instrumentZeroSince) != 0 {
		live := make(map[string]struct{}, len(names))
		for _, name := range names {
			live[name] = struct{}{}
		}
		next.collectMeta.EvictedDescriptors += c.sweepDescriptorUniverse(live, seq)
	}
	c.rebuildSeries = false
	attachCollectorSnapshot(next, nil)
	next.collector.exactOrder = ordered
	next.collector.flattened.value.Store(next)
}

func setCounterTotal(series *committedSeries, current SampleValue, attemptSeq uint64) {
	hadCurrent := series.desc != nil && series.desc.kind == kindCounter && series.counterCurrentSeq > 0
	if hadCurrent {
		series.counterPrevious = series.counterCurrent
		series.counterPreviousSeq = series.counterCurrentSeq
		series.counterHasPrev = true
	} else {
		series.counterPrevious = 0
		series.counterPreviousSeq = 0
		series.counterHasPrev = false
	}

	series.counterCurrent = current
	series.counterCurrentSeq = attemptSeq
	series.value = current // Value() for counters returns current total.
}
