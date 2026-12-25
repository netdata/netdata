// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"fmt"
	"maps"
	"math"
)

type memberState struct {
	labels []LabelSet
	known  bool
	misses int

	// Reuse numeric storage for this key. An empty slice means no reading.
	present    bool
	values     []SampleValue
	nextMisses int // -1 retires the identity on commit.
}

// Rows keeps the first labels for a key until retirement. Keys track membership,
// while labels identify series. Two retained keys with the same labels fail
// the whole Check or collection, as does leaving added rows unfinished.
// One writer calls Add, then EndListing or EndPoll even for empty results.
type Rows[K comparable] struct {
	output      *snapshotMeasureSetGaugeInstrument
	gap         MeasureSetPoint
	members     map[K]*memberState
	peakMembers int
	staged      bool // registered with this transaction
	ready       bool // EndListing or EndPoll has run
	checking    bool
	added       bool // a new key may collide with a retained row
}

// NewRows declares one snapshot gauge measure set with a fixed field schema.
// Use a meter backed by NewCollectorStore and reuse the group across cycles.
func NewRows[K comparable](m SnapshotMeter, name string, fields ...string) *Rows[K] {
	specs := make([]MeasureFieldSpec, len(fields))
	for i, n := range fields {
		specs[i].Name = n
	}
	output, ok := m.MeasureSetGauge(name, WithMeasureSetFields(specs...)).(*snapshotMeasureSetGaugeInstrument)
	if !ok {
		panic("metrix: NewRows requires a store-backed snapshot meter")
	}
	return &Rows[K]{
		output: output,
		gap:    gapPoint(len(fields)),
	}
}

func gapPoint(size int) MeasureSetPoint {
	values := make([]SampleValue, size)
	for i := range values {
		values[i] = math.NaN()
	}
	return MeasureSetPoint{Values: values}
}

// Known sees only the last committed membership from Check or Collect.
func (g *Rows[K]) Known(key K) bool {
	row := g.members[key]
	return row != nil && row.known
}

// Add captures the fields immediately. A nil map identifies a present entity
// without a reading. The last Add for this key wins.
func (g *Rows[K]) Add(key K, fields map[string]SampleValue, labels ...Label) {
	if g.ready {
		panic("metrix: rows already finished")
	}
	// A NaN, even inside a composite key, prevents lookup and deletion during rollback.
	if key != key {
		panic("metrix: row key must equal itself")
	}
	g.stage()
	row := g.members[key]
	if row == nil {
		row = new(memberState)
		if len(labels) > 0 {
			row.labels = []LabelSet{compileLabelSetForOwner(g.output.backend, labels...)}
		}
		if g.checking {
			g.output.validateCheckLabels(row.labels)
		}
		if g.members == nil {
			g.members = make(map[K]*memberState)
		}
		g.members[key] = row
		g.added = true
	}
	if fields == nil {
		row.values = row.values[:0]
	} else {
		schema := g.output.desc.measureSet
		point := measureSetPointInto(fields, schema, row.values[:cap(row.values)])
		validateMeasureSetPoint(point, schema, true)
		row.values = point.Values
	}
	row.present = true
}

// EndListing accepts membership changes only from a complete result.
// A partial listing can still supply readings for known keys.
func (g *Rows[K]) EndListing(complete bool) {
	g.finish(complete, 0)
}

// EndPoll retires missing rows after consecutive committed misses.
// Check can discover keys but never advances or resets a poll's miss count.
func (g *Rows[K]) EndPoll(retireAfter int) {
	if retireAfter < 1 {
		panic("metrix: expected a positive retirement threshold")
	}
	g.finish(true, retireAfter)
}

func (g *Rows[K]) finish(complete bool, retireAfter int) {
	if g.ready {
		panic("metrix: rows already finished")
	}
	g.stage()
	for _, row := range g.members {
		switch {
		case !complete && !row.known:
			row.nextMisses = -1
		case g.checking && retireAfter > 0: // Only EndPoll has a retirement threshold.
			row.nextMisses = row.misses
		case row.present:
			row.nextMisses = 0
		case !complete:
			row.nextMisses = row.misses
		case row.misses+1 >= retireAfter:
			row.nextMisses = -1
		default:
			row.nextMisses = row.misses + 1
		}
		if g.checking || row.nextMisses < 0 {
			continue
		}
		point := g.gap
		if len(row.values) > 0 {
			point = MeasureSetPoint{Values: row.values}
		}
		g.output.ObservePoint(point, row.labels...)
	}
	g.added = g.added && complete
	g.ready = true
}

func (g *Rows[K]) endMembership(commit bool) {
	g.peakMembers = max(g.peakMembers, len(g.members))
	for key, row := range g.members {
		if commit && g.ready {
			row.known, row.misses = row.nextMisses >= 0, row.nextMisses
		}
		if !row.known {
			delete(g.members, key)
			continue
		}
		row.present = false
		row.values = row.values[:0]
	}
	live := len(g.members)
	if live == 0 {
		g.members = nil
		g.peakMembers = 0
	} else if shouldShrink(g.peakMembers, live) {
		survivors := make(map[K]*memberState, live)
		maps.Copy(survivors, g.members)
		g.members = survivors
		g.peakMembers = live
	}
	g.staged, g.ready, g.checking, g.added = false, false, false, false
}

func (g *Rows[K]) validateMembership() error {
	if !g.ready {
		return fmt.Errorf("metrix: rows of %q were added without EndListing or EndPoll", g.output.desc.name)
	}
	// A key's labels are immutable. Only new members can introduce a collision.
	if !g.added || len(g.members) < 2 {
		return nil
	}
	seen := make(map[string]struct{}, len(g.members))
	for _, row := range g.members {
		if row.nextMisses < 0 {
			continue
		}
		// Meter labels and scope are common to every row in the group.
		_, key, err := labelsFromSet(row.labels, g.output.backend)
		if err != nil {
			return err
		}
		if _, ok := seen[key]; ok {
			return fmt.Errorf("metrix: two rows of %q have the same labels", g.output.desc.name)
		}
		seen[key] = struct{}{}
	}
	return nil
}

type cycleMember interface {
	validateMembership() error
	endMembership(commit bool)
}

func validateMembers(members []cycleMember) error {
	for _, member := range members {
		if err := member.validateMembership(); err != nil {
			return err
		}
	}
	return nil
}

// Enlist on the first Add, or on finish for an empty result. Aborts
// must also release rows if collection stops before the group finishes.
func (g *Rows[K]) stage() {
	if g.staged {
		return
	}
	c := g.output.backend.(*storeCore)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.registerMemberLocked(g)
	g.checking = c.checkMembers != nil
	g.staged = true
}

func (c *storeCore) registerMemberLocked(member cycleMember) {
	switch {
	case c.active != nil:
		c.active.members = append(c.active.members, member)
	case c.checkMembers != nil:
		c.checkMembers = append(c.checkMembers, member)
	default:
		panic(errCycleInactive)
	}
}
