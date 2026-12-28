// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"weak"
)

type snapshotSeriesIndex struct {
	// Only flattened indexes can share the immutable identities of measure-set fields.
	measures               *measureLayout
	hostScopes             []HostScope
	freshVisibleHostScopes []HostScope
	defaultScope           snapshotScopeIndex
	hasDefaultScope        bool
	byScope                map[string]*snapshotScopeIndex
	// scalars lists the indexed scalar series in iteration order (scope, name, labels key);
	// every scope's names and per-name slices are carved from it. The snapshot that replaces
	// this one starts its own index from it (see attachCollectorSnapshot).
	scalars []*committedSeries
	// singleHostScope backs the common unscoped catalog without a slice allocation.
	singleHostScope [1]HostScope
}

type snapshotScopeIndex struct {
	byName map[string][]*committedSeries
	// Keep metadata separate so structured families never enter scalar iteration.
	structuredMetaByName map[string]*instrumentDescriptor
	names                []string
}

type indexedHostScope struct {
	scope HostScope
	fresh bool
}

type retryableLazyPointer[T any] struct {
	value atomic.Pointer[T]
	mu    sync.Mutex
}

func (lazy *retryableLazyPointer[T]) get(build func() *T) *T {
	if value := lazy.value.Load(); value != nil {
		return value
	}

	lazy.mu.Lock()
	defer lazy.mu.Unlock()
	if value := lazy.value.Load(); value != nil {
		return value
	}
	value := build()
	lazy.value.Store(value)
	return value
}

// attachCollectorSnapshot gives a collector snapshot its lazy read state just before it is
// published. previous is the snapshot it replaces: if a reader already built previous's
// index, its scalar order becomes this snapshot's ordering hint. An order that was never
// built is not looked for further back, so a hint keeps the series of at most the one
// snapshot before the one holding it. The index is loaded atomically, so a reader still
// building previous's index only means no hint.
func attachCollectorSnapshot(snapshot, previous *readSnapshot) *readSnapshot {
	state := &collectorSnapshotState{}
	if previous != nil && previous.collector != nil {
		if flat := previous.collector.flattened.value.Load(); flat != nil && flat != previous {
			state.flatOrderHint = weak.Make(flat.index)
		}
		if index := previous.collector.index.value.Load(); index != nil {
			state.scalarOrderHint = index.scalars
		}
	}
	snapshot.collector = state
	return snapshot
}

func (snapshot *readSnapshot) collectorFlattenedSnapshot() *readSnapshot {
	return snapshot.collector.flattened.get(func() *readSnapshot {
		if scalarOnlySeries(snapshot.series) {
			// Flattening keeps gauge and counter series as they are and rewrites only the
			// other kinds, so a snapshot holding nothing else is its own flattened view:
			// same series, collect meta and index.
			return snapshot
		}
		return attachCollectorSnapshot(flattenSnapshot(snapshot), nil)
	})
}

// scalarOnlySeries reports whether every series is a gauge or a counter. A series without a
// descriptor counts as not scalar: flattening drops it.
func scalarOnlySeries(series map[string]*committedSeries) bool {
	for _, s := range series {
		if s.desc == nil || !isScalarKind(s.desc.kind) {
			return false
		}
	}
	return true
}

func (snapshot *readSnapshot) seriesIndex() *snapshotSeriesIndex {
	if snapshot.index != nil {
		return snapshot.index
	}
	state := snapshot.collector
	return state.index.get(func() *snapshotSeriesIndex {
		if state.exactOrder != nil {
			index := &snapshotSeriesIndex{hasDefaultScope: true}
			index.hostScopes = index.singleHostScope[:]
			index.freshVisibleHostScopes = index.hostScopes
			indexOrderedScalars(index, state.exactOrder)
			state.exactOrder = nil
			return index
		}
		index := buildSnapshotSeriesIndex(snapshot.series, snapshot.collectMeta, state.scalarOrderHint)
		// The index has its own order now; dropping the hint releases the previous snapshot's series.
		state.scalarOrderHint = nil
		return index
	})
}

// buildSnapshotSeriesIndex indexes series. scalarOrderHint, if not nil, is an earlier
// snapshot's index order (snapshotSeriesIndex.scalars); it is used only if it proves to be
// this snapshot's order too (see orderScalarsByHint).
func buildSnapshotSeriesIndex(
	series map[string]*committedSeries,
	meta CollectMeta,
	scalarOrderHint []*committedSeries,
) *snapshotSeriesIndex {
	index := &snapshotSeriesIndex{}
	var (
		defaultHostScope indexedHostScope
		hasDefaultHost   bool
		hostScopes       map[string]indexedHostScope
		// scalars collects scalar series once; sorting them by scope, name and labels
		// key yields every scope's name list and per-name series slices without
		// per-name allocation.
		scalars = make([]*committedSeries, 0, len(series))
	)

	for _, item := range series {
		fresh := freshSeriesVisible(item, meta)
		if item.hostScopeKey == "" {
			defaultHostScope.scope = item.hostScope
			defaultHostScope.fresh = defaultHostScope.fresh || fresh
			hasDefaultHost = true
		} else {
			if hostScopes == nil {
				hostScopes = make(map[string]indexedHostScope)
			}
			hostScope := hostScopes[item.hostScopeKey]
			hostScope.scope = item.hostScope
			hostScope.fresh = hostScope.fresh || fresh
			hostScopes[item.hostScopeKey] = hostScope
		}
		if item.desc == nil {
			continue
		}
		scope := index.ensureScope(item.hostScopeKey)
		if !isScalarKind(item.desc.kind) {
			if scope.structuredMetaByName == nil {
				scope.structuredMetaByName = make(map[string]*instrumentDescriptor)
			}
			scope.structuredMetaByName[item.name] = item.desc
			continue
		}
		scalars = append(scalars, item)
	}
	indexScalarSeries(index, scalars, series, scalarOrderHint)

	totalScopes := len(hostScopes)
	freshScopes := 0
	if hasDefaultHost {
		totalScopes++
		if defaultHostScope.fresh {
			freshScopes++
		}
	}
	for _, hostScope := range hostScopes {
		if hostScope.fresh {
			freshScopes++
		}
	}

	if totalScopes == 1 && hasDefaultHost {
		index.singleHostScope[0] = cloneHostScope(defaultHostScope.scope)
		index.hostScopes = index.singleHostScope[:]
	} else if totalScopes > 0 {
		index.hostScopes = make([]HostScope, 0, totalScopes)
		if hasDefaultHost {
			index.hostScopes = append(index.hostScopes, cloneHostScope(defaultHostScope.scope))
		}
		keys := make([]string, 0, len(hostScopes))
		for key := range hostScopes {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			index.hostScopes = append(index.hostScopes, cloneHostScope(hostScopes[key].scope))
		}
	}

	if freshScopes == totalScopes {
		index.freshVisibleHostScopes = index.hostScopes
	} else if freshScopes > 0 {
		index.freshVisibleHostScopes = make([]HostScope, 0, freshScopes)
		if hasDefaultHost && defaultHostScope.fresh {
			index.freshVisibleHostScopes = append(index.freshVisibleHostScopes, index.hostScopes[0])
		}
		for _, scope := range index.hostScopes {
			if scope.ScopeKey == "" {
				continue
			}
			if hostScopes[scope.ScopeKey].fresh {
				index.freshVisibleHostScopes = append(index.freshVisibleHostScopes, scope)
			}
		}
	}

	return index
}

// indexScalarSeries puts scalars in index order, by scope, name and labels key, and carves
// each scope's names and per-name series from the ordered slice. Keys are unique per series,
// so the order is total. scalars are all the scalar series of series, in any order.
func indexScalarSeries(
	index *snapshotSeriesIndex,
	scalars []*committedSeries,
	series map[string]*committedSeries,
	hint []*committedSeries,
) {
	if len(scalars) == 0 {
		return
	}
	ordered := false
	if len(hint) >= len(scalars) {
		ordered = orderScalarsByHint(scalars, series, hint)
		if !ordered {
			// The failed attempt may have overwritten scalars.
			scalars = scalars[:0]
			for _, s := range series {
				if s.desc != nil && isScalarKind(s.desc.kind) {
					scalars = append(scalars, s)
				}
			}
		}
	}
	if !ordered {
		slices.SortFunc(scalars, func(a, b *committedSeries) int {
			if c := strings.Compare(a.hostScopeKey, b.hostScopeKey); c != 0 {
				return c
			}
			if c := strings.Compare(a.name, b.name); c != 0 {
				return c
			}
			return strings.Compare(a.labelsKey, b.labelsKey)
		})
	}
	indexOrderedScalars(index, scalars)
}

func indexOrderedScalars(index *snapshotSeriesIndex, scalars []*committedSeries) {
	index.scalars = scalars
	for start := 0; start < len(scalars); {
		scopeKey := scalars[start].hostScopeKey
		end := start
		names := 0
		for end < len(scalars) && scalars[end].hostScopeKey == scopeKey {
			if end == start || scalars[end].name != scalars[end-1].name {
				names++
			}
			end++
		}
		scope := index.ensureScope(scopeKey)
		scope.byName = make(map[string][]*committedSeries, names)
		scope.names = make([]string, 0, names)
		for i := start; i < end; {
			j := i + 1
			for j < end && scalars[j].name == scalars[i].name {
				j++
			}
			scope.byName[scalars[i].name] = scalars[i:j:j]
			scope.names = append(scope.names, scalars[i].name)
			i = j
		}
		start = end
	}
}

// orderScalarsByHint writes into scalars, in hint order, the series of series that hint
// names, and reports whether that is this snapshot's index order. On false, scalars may have
// been partly overwritten.
//
// hint is an earlier snapshot's index order: its entries are in index order and their keys
// are distinct (one entry per key of that snapshot); hint is trusted for nothing else. Each
// entry is resolved by key in this snapshot and accepted only if the series found is a scalar
// that sorts to the entry's position, that is, has its scope, name and labels key. The
// identity pointer settles that in the common case; a series whose host scope was refreshed,
// or that was re-created under the same key, has a new identity with the same order fields.
// Accepted series are therefore distinct scalars of this snapshot, in index order, and
// len(scalars) of them are all of them. Entries that resolve to nothing, to a non-scalar or to
// a series sorting elsewhere are skipped: a subsequence of an index order is still ordered.
// The check costs one map lookup per hint entry and allocates nothing; it stops at the first
// skip beyond len(hint)-len(scalars), which already rules out naming every scalar.
func orderScalarsByHint(scalars []*committedSeries, series map[string]*committedSeries, hint []*committedSeries) bool {
	spare := len(hint) - len(scalars)
	n := 0
	for _, prev := range hint {
		s := series[prev.key]
		if s == nil || s.desc == nil || !isScalarKind(s.desc.kind) || !sameIndexPosition(s, prev) {
			if spare--; spare < 0 {
				return false
			}
			continue
		}
		if n == len(scalars) {
			return false
		}
		scalars[n] = s
		n++
	}
	return n == len(scalars)
}

// sameIndexPosition reports whether a and b sort to the same index position.
func sameIndexPosition(a, b *committedSeries) bool {
	if a.seriesIdentity == b.seriesIdentity {
		return true
	}
	return a.hostScopeKey == b.hostScopeKey && a.name == b.name && a.labelsKey == b.labelsKey
}

func (index *snapshotSeriesIndex) ensureScope(scopeKey string) *snapshotScopeIndex {
	if scopeKey == "" {
		index.hasDefaultScope = true
		return &index.defaultScope
	}
	if index.byScope == nil {
		index.byScope = make(map[string]*snapshotScopeIndex)
	}
	scope := index.byScope[scopeKey]
	if scope == nil {
		scope = &snapshotScopeIndex{}
		index.byScope[scopeKey] = scope
	}
	return scope
}

func (index *snapshotSeriesIndex) scope(scopeKey string) *snapshotScopeIndex {
	if scopeKey == "" {
		if index.hasDefaultScope {
			return &index.defaultScope
		}
		return nil
	}
	return index.byScope[scopeKey]
}

func freshSeriesVisible(series *committedSeries, meta CollectMeta) bool {
	if series.desc == nil {
		return false
	}
	if series.desc.freshness == FreshnessCommitted {
		return true
	}
	return meta.LastAttemptStatus == CollectStatusSuccess &&
		series.meta.LastSeenSuccessSeq == meta.LastSuccessSeq
}

func cloneHostScopes(scopes []HostScope) []HostScope {
	if len(scopes) == 0 {
		return nil
	}
	cloned := make([]HostScope, len(scopes))
	for i, scope := range scopes {
		cloned[i] = cloneHostScope(scope)
	}
	return cloned
}
