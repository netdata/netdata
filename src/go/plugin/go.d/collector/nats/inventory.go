// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// pollMode says what a poll may change in the entity inventory and whether it writes readings.
type pollMode int

const (
	// probe admits the entities of a detection poll and writes no readings.
	probe pollMode = iota
	// complete admits new entities, writes their readings and retires the entities that are gone.
	complete
	// partial keeps the last complete inventory: it writes the readings it has and gaps for the rest.
	partial
)

// entityGroup is the inventory of one entity kind: accounts, routes, gateway connections of one direction or leaf
// node connections.
type entityGroup struct {
	readings
	members map[entityKey]*entity
}

// entityKey holds the values of the labels that identify an entity within its group.
type entityKey [4]string

type entity struct {
	ownLabels []metrix.Label
	labelSet  metrix.LabelSet // the labels of the entity and of the server
	seen      bool            // reported by the current poll
}

// updateEntities writes the readings of a poll as its mode allows and updates the inventory. Only a probe or
// complete poll adds or retires entities. A partial poll never reuses a previous reading: a known entity without a
// reading gets a gap.
func (c *Collector) updateEntities(res *pollResult, mode pollMode) {
	if res.accounts != nil {
		c.writeAccounts(res.accounts.Accounts, mode)
	}
	if res.routes != nil {
		c.writeRoutes(res.routes.Routes, mode)
	}
	if res.gateways != nil {
		c.writeGateways(res.gateways, mode)
	}
	if res.leafNodes != nil {
		c.writeLeafNodes(res.leafNodes.LeafNodes, mode)
	}

	for _, group := range c.metrics.entityGroups() {
		for key, e := range group.members {
			switch {
			case e.seen:
				e.seen = false
			case mode == partial:
				group.observeGap(e.labelSet)
			default:
				delete(group.members, key)
			}
		}
	}
}

// writeEntity marks the entity with these labels as seen, admitting it unless the poll is partial, and writes its
// readings unless the poll is a probe.
func (c *Collector) writeEntity(
	group *entityGroup,
	mode pollMode,
	labels []metrix.Label,
	fields map[string]metrix.SampleValue,
) {
	key := newEntityKey(labels)
	e := group.members[key]
	if e == nil {
		if mode == partial {
			return
		}
		e = &entity{
			ownLabels: slices.Clone(labels),
			labelSet:  c.newEntityLabelSet(labels),
		}
		group.members[key] = e
	}

	e.seen = true
	if mode != probe {
		group.ObserveFields(fields, e.labelSet)
	}
}

// relabelEntities gives every known entity the current server labels.
func (c *Collector) relabelEntities() {
	for _, group := range c.metrics.entityGroups() {
		for _, e := range group.members {
			e.labelSet = c.newEntityLabelSet(e.ownLabels)
		}
	}
}

func (c *Collector) newEntityLabelSet(ownLabels []metrix.Label) metrix.LabelSet {
	return c.metrics.meter.LabelSet(slices.Concat(ownLabels, c.server.labels)...)
}

func newEntityKey(labels []metrix.Label) entityKey {
	var key entityKey
	for i, label := range labels {
		key[i] = label.Value
	}
	return key
}
