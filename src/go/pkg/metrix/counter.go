// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

// snapshotCounterInstrument writes sampled monotonic totals.
type snapshotCounterInstrument struct {
	backend meterBackend
	desc    *instrumentDescriptor
	scope   HostScope
	base    []LabelSet
	bound   boundSeries[stagedCounter]
}

func (i *snapshotCounterInstrument) hostScope() HostScope {
	return i.scope
}

// statefulCounterInstrument writes maintained counter deltas.
type statefulCounterInstrument struct {
	backend meterBackend
	desc    *instrumentDescriptor
	scope   HostScope
	base    []LabelSet
}

func (i *statefulCounterInstrument) hostScope() HostScope {
	return i.scope
}

// stagedCounter holds one in-cycle counter current total for a series identity.
type stagedCounter struct {
	key          string
	name         string
	hostScopeKey string
	hostScope    HostScope
	labels       []Label
	labelsKey    string
	desc         *instrumentDescriptor
	current      SampleValue
}

// Counter declares or reuses a snapshot counter under this meter.
func (m *snapshotMeter) Counter(name string, opts ...InstrumentOption) SnapshotCounter {
	desc, err := m.backend.registerInstrument(metricName(m.prefix, name), kindCounter, modeSnapshot, opts...)
	if err != nil {
		panic(err)
	}
	return &snapshotCounterInstrument{
		backend: m.backend,
		desc:    desc,
		scope:   m.scope,
		base:    appendLabelSets(m.sets, nil),
	}
}

// Counter declares or reuses a stateful counter under this meter.
func (m *statefulMeter) Counter(name string, opts ...InstrumentOption) StatefulCounter {
	desc, err := m.backend.registerInstrument(metricName(m.prefix, name), kindCounter, modeStateful, opts...)
	if err != nil {
		panic(err)
	}
	return &statefulCounterInstrument{
		backend: m.backend,
		desc:    desc,
		scope:   m.scope,
		base:    appendLabelSets(m.sets, nil),
	}
}

// ObserveTotal writes one monotonic total sample for this collect cycle.
func (c *snapshotCounterInstrument) ObserveTotal(v SampleValue, labels ...LabelSet) {
	if core, ok := c.backend.(*storeCore); ok && len(labels) == 0 {
		core.recordBoundCounterObserveTotal(c.desc, c.scope, v, c.base, &c.bound)
		return
	}
	c.backend.recordCounterObserveTotal(c.desc, c.scope, v, appendLabelSets(c.base, labels))
}

// Add accumulates a delta for this collect cycle.
func (c *statefulCounterInstrument) Add(delta SampleValue, labels ...LabelSet) {
	c.backend.recordCounterAdd(c.desc, c.scope, delta, appendLabelSets(c.base, labels))
}

// recordCounterObserveTotal writes one sampled monotonic total for snapshot counters.
func (c *storeCore) recordCounterObserveTotal(desc *instrumentDescriptor, scope HostScope, value SampleValue, sets []LabelSet) {
	mustFiniteSample(value)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.active == nil {
		panic(errCycleInactive)
	}

	labels, labelsKey, err := labelsFromSet(sets, c)
	if err != nil {
		panic(err)
	}
	scope, ok := c.prepareHostScopeForWriteLocked(scope)
	if !ok {
		return
	}

	key := makeSeriesKey(scope.ScopeKey, desc.name, labelsKey)
	if entry := c.stageCounterTotalLocked(desc, scope, labels, labelsKey, key); entry != nil {
		entry.current = value // last-write-wins in-cycle
	}
}

// recordBoundCounterObserveTotal is recordCounterObserveTotal for a handle written without
// call-site labels. A repeated write in the same cycle stores into the entry the handle
// staged (see boundSeries).
func (c *storeCore) recordBoundCounterObserveTotal(
	desc *instrumentDescriptor,
	scope HostScope,
	value SampleValue,
	sets []LabelSet,
	bound *boundSeries[stagedCounter],
) {
	mustFiniteSample(value)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.active == nil {
		panic(errCycleInactive)
	}
	if bound.seq == c.active.seq && bound.entry.desc == desc {
		bound.entry.current = value
		return
	}

	scope, ok := bound.prepare(c, desc, scope, sets)
	if !ok {
		return
	}
	entry := c.stageCounterTotalLocked(desc, scope, bound.labels, bound.labelsKey, bound.key)
	if entry == nil {
		return
	}
	entry.current = value
	bound.seq, bound.entry = c.active.seq, entry
}

// stageCounterTotalLocked returns the active frame's counter entry for key, staging it on the
// key's first write. It returns nil when an incompatible same-key write is dropped.
func (c *storeCore) stageCounterTotalLocked(
	desc *instrumentDescriptor,
	scope HostScope,
	labels []Label,
	labelsKey, key string,
) *stagedCounter {
	entry, ok := c.active.counters[key]
	if ok && entry.desc != desc {
		canonical, proceed := c.reconcileSameKeyDesc(key, entry.desc, desc)
		if !proceed {
			return nil
		}
		entry.desc = canonical
	}
	if !ok {
		entry = c.active.counterSlab.next()
		*entry = stagedCounter{
			key:          key,
			name:         desc.name,
			hostScopeKey: scope.ScopeKey,
			hostScope:    scope,
			labels:       labels,
			labelsKey:    labelsKey,
			desc:         desc,
		}
		stageEntry(&c.active.counters, key, entry)
	}
	return entry
}

// recordCounterAdd accumulates delta for stateful counters.
func (c *storeCore) recordCounterAdd(desc *instrumentDescriptor, scope HostScope, delta SampleValue, sets []LabelSet) {
	mustFiniteSample(delta)

	if delta < 0 {
		panic(errCounterNegativeDelta)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.active == nil {
		panic(errCycleInactive)
	}

	labels, labelsKey, err := labelsFromSet(sets, c)
	if err != nil {
		panic(err)
	}
	scope, ok := c.prepareHostScopeForWriteLocked(scope)
	if !ok {
		return
	}

	key := makeSeriesKey(scope.ScopeKey, desc.name, labelsKey)
	entry, ok := c.active.counters[key]
	if ok && entry.desc != desc {
		canonical, proceed := c.reconcileSameKeyDesc(key, entry.desc, desc)
		if !proceed {
			return
		}
		entry.desc = canonical
	}
	if !ok {
		baseline := SampleValue(0)
		if existing := c.baselineSeriesForWrite(key, desc); existing != nil {
			baseline = existing.counterCurrent
		}
		entry = c.active.counterSlab.next()
		*entry = stagedCounter{
			key:          key,
			name:         desc.name,
			hostScopeKey: scope.ScopeKey,
			hostScope:    scope,
			labels:       labels,
			labelsKey:    labelsKey,
			desc:         desc,
			current:      baseline,
		}
		stageEntry(&c.active.counters, key, entry)
	}
	entry.current += delta
}
