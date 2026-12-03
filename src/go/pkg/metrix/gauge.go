// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

// snapshotGaugeInstrument writes sampled absolute gauge values.
type snapshotGaugeInstrument struct {
	backend meterBackend
	desc    *instrumentDescriptor
	scope   HostScope
	base    []LabelSet
	bound   boundSeries[stagedGauge]
}

func (i *snapshotGaugeInstrument) hostScope() HostScope {
	return i.scope
}

// statefulGaugeInstrument writes maintained gauge values.
type statefulGaugeInstrument struct {
	backend meterBackend
	desc    *instrumentDescriptor
	scope   HostScope
	base    []LabelSet
	bound   boundSeries[stagedGauge]
}

func (i *statefulGaugeInstrument) hostScope() HostScope {
	return i.scope
}

// stagedGauge holds one in-cycle gauge sample for a single series identity.
type stagedGauge struct {
	key          string
	name         string
	hostScopeKey string
	hostScope    HostScope
	labels       []Label
	labelsKey    string
	desc         *instrumentDescriptor
	value        SampleValue
}

// Gauge declares or reuses a snapshot gauge under this meter.
func (m *snapshotMeter) Gauge(name string, opts ...InstrumentOption) SnapshotGauge {
	desc, err := m.backend.registerInstrument(metricName(m.prefix, name), kindGauge, modeSnapshot, opts...)
	if err != nil {
		panic(err)
	}
	return &snapshotGaugeInstrument{
		backend: m.backend,
		desc:    desc,
		scope:   m.scope,
		base:    appendLabelSets(m.sets, nil),
	}
}

// Gauge declares or reuses a stateful gauge under this meter.
func (m *statefulMeter) Gauge(name string, opts ...InstrumentOption) StatefulGauge {
	desc, err := m.backend.registerInstrument(metricName(m.prefix, name), kindGauge, modeStateful, opts...)
	if err != nil {
		panic(err)
	}
	return &statefulGaugeInstrument{
		backend: m.backend,
		desc:    desc,
		scope:   m.scope,
		base:    appendLabelSets(m.sets, nil),
	}
}

// Observe writes one absolute gauge value for this collect cycle.
func (g *snapshotGaugeInstrument) Observe(v SampleValue, labels ...LabelSet) {
	if core, ok := g.backend.(*storeCore); ok && len(labels) == 0 {
		core.recordBoundGaugeSet(g.desc, g.scope, v, g.base, &g.bound)
		return
	}
	g.backend.recordGaugeSet(g.desc, g.scope, v, appendLabelSets(g.base, labels))
}

// Set overwrites the staged gauge value for this collect cycle.
func (g *statefulGaugeInstrument) Set(v SampleValue, labels ...LabelSet) {
	if core, ok := g.backend.(*storeCore); ok && len(labels) == 0 {
		core.recordBoundGaugeSet(g.desc, g.scope, v, g.base, &g.bound)
		return
	}
	g.backend.recordGaugeSet(g.desc, g.scope, v, appendLabelSets(g.base, labels))
}

// Add accumulates on top of the committed baseline for this collect cycle.
func (g *statefulGaugeInstrument) Add(delta SampleValue, labels ...LabelSet) {
	g.backend.recordGaugeAdd(g.desc, g.scope, delta, appendLabelSets(g.base, labels))
}

// recordGaugeSet writes one gauge sample into the active frame (last-write-wins in-cycle).
func (c *storeCore) recordGaugeSet(desc *instrumentDescriptor, scope HostScope, value SampleValue, sets []LabelSet) {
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
	if entry := c.stageGaugeLocked(desc, scope, labels, labelsKey, key); entry != nil {
		entry.value = value
	}
}

// recordBoundGaugeSet is recordGaugeSet for a handle written without call-site labels. A
// repeated write in the same cycle stores into the entry the handle staged (see boundSeries).
func (c *storeCore) recordBoundGaugeSet(
	desc *instrumentDescriptor,
	scope HostScope,
	value SampleValue,
	sets []LabelSet,
	bound *boundSeries[stagedGauge],
) {
	mustFiniteSample(value)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.active == nil {
		panic(errCycleInactive)
	}
	if bound.seq == c.active.seq && bound.entry.desc == desc {
		bound.entry.value = value
		return
	}

	scope, ok := bound.prepare(c, desc, scope, sets)
	if !ok {
		return
	}
	entry := c.stageGaugeLocked(desc, scope, bound.labels, bound.labelsKey, bound.key)
	if entry == nil {
		return
	}
	entry.value = value
	bound.seq, bound.entry = c.active.seq, entry
}

// stageGaugeLocked returns the active frame's gauge entry for key, staging it on the key's
// first write. It returns nil when an incompatible same-key write is dropped.
func (c *storeCore) stageGaugeLocked(
	desc *instrumentDescriptor,
	scope HostScope,
	labels []Label,
	labelsKey, key string,
) *stagedGauge {
	entry, ok := c.active.gauges[key]
	if ok && entry.desc != desc {
		canonical, proceed := c.reconcileSameKeyDesc(key, entry.desc, desc)
		if !proceed {
			return nil
		}
		entry.desc = canonical
	}
	if !ok {
		entry = c.active.gaugeSlab.next()
		*entry = stagedGauge{
			key:          key,
			name:         desc.name,
			hostScopeKey: scope.ScopeKey,
			hostScope:    scope,
			labels:       labels,
			labelsKey:    labelsKey,
			desc:         desc,
		}
		stageEntry(&c.active.gauges, key, entry)
	}
	return entry
}

// recordGaugeAdd accumulates delta into the active frame using committed baseline on first write.
func (c *storeCore) recordGaugeAdd(desc *instrumentDescriptor, scope HostScope, delta SampleValue, sets []LabelSet) {
	mustFiniteSample(delta)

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
	entry, ok := c.active.gauges[key]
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
			baseline = existing.value
		}
		entry = c.active.gaugeSlab.next()
		*entry = stagedGauge{
			key:          key,
			name:         desc.name,
			hostScopeKey: scope.ScopeKey,
			hostScope:    scope,
			labels:       labels,
			labelsKey:    labelsKey,
			desc:         desc,
			value:        baseline,
		}
		stageEntry(&c.active.gauges, key, entry)
	}
	entry.value += delta
}
