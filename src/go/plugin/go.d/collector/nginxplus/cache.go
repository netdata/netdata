// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// Keep just the labels needed to publish gaps for recently seen entities.
// Each group owns its own keys. A peer's display name is not its identity.
type entityGroup struct {
	metricSet
	meter   metrix.SnapshotMeter
	members map[entityID]*entity
}

type entityID struct {
	name, zone, address string
}

type entity struct {
	labels metrix.LabelSet
	seen   bool
	misses int
}

func newEntityGroup(meter metrix.SnapshotMeter, name string, fields ...string) entityGroup {
	return entityGroup{
		metricSet: newMetricSet(meter, name, fields...),
		meter:     meter,
		members:   make(map[entityID]*entity),
	}
}

func (g *entityGroup) track(id entityID, labels ...metrix.Label) metrix.LabelSet {
	e := g.members[id]
	if e == nil {
		e = &entity{labels: g.meter.LabelSet(labels...)}
		g.members[id] = e
	}
	e.seen = true
	return e.labels
}

func (g *entityGroup) named(key, name string) metrix.LabelSet {
	return g.track(entityID{name: name}, metrix.Label{Key: key, Value: name})
}

// On the third consecutive miss, omit the series so chartengine retires
// the instance. Failed polls never reach this step.
func (g *entityGroup) finishPoll(probe bool) {
	for id, e := range g.members {
		if e.seen {
			e.seen = false
			e.misses = 0
			continue
		}
		if probe {
			continue
		}
		e.misses++
		if e.misses >= 3 {
			delete(g.members, id)
			continue
		}
		g.ObservePoint(g.gap, e.labels)
	}
}
