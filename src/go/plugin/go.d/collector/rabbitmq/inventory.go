// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"slices"
	"strconv"
	"strings"
	"time"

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

// entityGroup is the inventory of one entity kind: nodes, cluster links, virtual hosts or queues.
type entityGroup struct {
	gauge   metrix.SnapshotMeasureSetGauge
	gap     metrix.MeasureSetPoint // NaN in every field
	members map[string]*entity     // by instanceKey
}

type entity struct {
	identity []metrix.Label // the labels that make the chart ID
	metadata []metrix.Label // the other labels of the entity, such as the queue type
	labels   metrix.LabelSet
	seen     bool // reported by the current poll
}

// updateEntities writes the readings of a poll as its mode allows and updates the inventory. Only a probe or
// complete poll adds or retires entities. A partial poll never reuses a previous reading: a known entity without a
// reading gets a gap.
func (c *Collector) updateEntities(res *pollResult, mode pollMode) {
	c.writeNodes(res.nodes, mode)
	c.writeVhosts(res.vhosts, mode)
	c.writeQueues(res.queues, mode)

	for _, group := range [...]*entityGroup{&c.metrics.nodes, &c.metrics.peers, &c.metrics.vhosts, &c.metrics.queues} {
		for key, e := range group.members {
			switch {
			case e.seen:
				e.seen = false
			case mode == partial:
				group.gauge.ObservePoint(group.gap, e.labels)
			default:
				delete(group.members, key)
			}
		}
	}
}

// track marks the entity with this identity as seen, admitting it unless the poll is partial. It returns the entity
// when the poll writes its readings: never in probe mode. An entity whose names give the chart ID of another
// entity is skipped: the first one keeps the chart. Changed metadata replaces the labels of a known entity: a queue
// deleted and declared again with another type between two polls keeps its identity.
func (c *Collector) track(
	group *entityGroup,
	mode pollMode,
	identity []metrix.Label,
	metadata ...metrix.Label,
) *entity {
	key := instanceKey(identity)
	e := group.members[key]
	switch {
	case e == nil && mode == partial:
		return nil
	case e == nil:
		e = &entity{
			identity: identity,
		}
		c.setEntityLabels(e, metadata)
		group.members[key] = e
	case !slices.Equal(e.identity, identity):
		c.Limit("rabbitmq:duplicate-instance", 1, time.Hour).
			Warningf("skipping %s: its chart ID is taken by %s", formatIdentity(identity), formatIdentity(e.identity))
		return nil
	case !slices.Equal(e.metadata, metadata):
		c.setEntityLabels(e, metadata)
	}

	e.seen = true
	if mode == probe {
		return nil
	}
	return e
}

func (c *Collector) setEntityLabels(e *entity, metadata []metrix.Label) {
	e.metadata = metadata
	e.labels = c.metrics.meter.LabelSet(slices.Concat(e.identity, metadata, c.cluster.labels)...)
}

// chartIDReplacer is the label value sanitizer of the chart engine (chartengine/identity.go). Names that differ only
// in the characters it replaces, such as app.one and app_one, give one chart ID and must give one inventory key.
var chartIDReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

// instanceKey returns the chart ID suffix of an entity as the chart engine builds it from the identity labels, which
// are in the order of the template's instances.by_labels: sanitized values joined by "_", a blank one as "empty",
// and no suffix when all are blank.
func instanceKey(identity []metrix.Label) string {
	parts := make([]string, len(identity))
	hasValue := false
	for i, label := range identity {
		part := chartIDReplacer.Replace(label.Value)
		if strings.TrimSpace(part) == "" {
			part = "empty"
		} else {
			hasValue = true
		}
		parts[i] = part
	}
	if !hasValue {
		return ""
	}
	return strings.Join(parts, "_")
}

func formatIdentity(identity []metrix.Label) string {
	parts := make([]string, len(identity))
	for i, label := range identity {
		parts[i] = label.Key + "=" + strconv.Quote(label.Value)
	}
	return strings.Join(parts, " ")
}
