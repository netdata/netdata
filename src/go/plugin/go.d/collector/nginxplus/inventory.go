// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// retireAfterMisses is the number of successful polls in a row without an entity after which its charts end.
const retireAfterMisses = 3

// entityGroup is the inventory of one entity kind, for example HTTP server zones or the servers of HTTP upstreams.
type entityGroup struct {
	readings
	meter   metrix.SnapshotMeter
	members map[entityKey]*entity
}

// entityKey identifies an entity within its group. The display name of an upstream server is only a label, because
// the server keeps its charts when the name changes.
type entityKey struct {
	name, zone, address string
}

type entity struct {
	labels metrix.LabelSet
	fields map[string]metrix.SampleValue // nil if the last poll did not report the entity
	misses int
}

func newEntityGroup(meter metrix.SnapshotMeter, name string, fields map[string]metrix.SampleValue) entityGroup {
	return entityGroup{
		readings: newReadings(meter, name, fields),
		meter:    meter,
		members:  make(map[entityKey]*entity),
	}
}

// track keeps the readings of an entity until write, and adds the entity if it is new.
func (g *entityGroup) track(key entityKey, fields map[string]metrix.SampleValue, labels ...metrix.Label) {
	e := g.members[key]
	if e == nil {
		e = &entity{labels: g.meter.LabelSet(labels...)}
		g.members[key] = e
	}
	e.fields = fields
}

// write publishes the tracked readings. An entity that the last poll did not report gets gaps, and on its third miss
// nothing, so that its charts expire.
func (g *entityGroup) write() {
	for key, e := range g.members {
		if e.fields != nil {
			e.misses = 0
			g.ObserveFields(e.fields, e.labels)
			continue
		}
		e.misses++
		if e.misses == retireAfterMisses {
			delete(g.members, key)
			continue
		}
		g.observeGap(e.labels)
	}
}

// reset drops the readings of the previous poll and keeps the entities.
func (g *entityGroup) reset() {
	for _, e := range g.members {
		e.fields = nil
	}
}
