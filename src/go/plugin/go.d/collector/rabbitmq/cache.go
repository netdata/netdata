// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type pollMode int

const (
	probe pollMode = iota
	complete
	partial
)

// Only a complete inventory can add or retire entities. During a partial poll, keep
// the last complete membership but never reuse a previous measurement.
func (c *Collector) updateEntities(s *snapshot, mode pollMode) {
	c.collectNodes(s.nodes, mode)
	c.collectVhosts(s.vhosts, mode)
	c.collectQueues(s.queues, mode)

	for _, group := range []*entityGroup{&c.metrics.nodes, &c.metrics.peers, &c.metrics.vhosts, &c.metrics.queues} {
		for key, item := range group.members {
			switch {
			case item.seen:
				item.seen = false
			case mode == partial:
				group.gauge.ObservePoint(group.gap, item.labels)
			default:
				delete(group.members, key)
			}
		}
	}
}

type entityGroup struct {
	gauge   metrix.SnapshotMeasureSetGauge
	gap     metrix.MeasureSetPoint
	members map[string]*entity
}

type entity struct {
	identity []metrix.Label
	labels   metrix.LabelSet
	seen     bool
}

func (c *Collector) track(
	group *entityGroup,
	mode pollMode,
	identity []metrix.Label,
	metadata ...metrix.Label,
) *entity {
	key := instanceKey(identity)
	item := group.members[key]
	if item == nil {
		if mode == partial {
			return nil
		}
		item = &entity{
			identity: identity,
			labels:   c.labels(append(identity, metadata...)...),
		}
		group.members[key] = item
	} else if !slices.Equal(item.identity, identity) {
		c.Limit("rabbitmq:duplicate-instance", 1, time.Hour).Warning("RabbitMQ names produce the same chart ID, skipping duplicate")
		return nil
	}
	item.seen = true
	if mode == probe {
		return nil
	}
	return item
}

func (c *Collector) labels(extra ...metrix.Label) metrix.LabelSet {
	return c.metrics.meter.LabelSet(append(extra,
		metrix.Label{
			Key:   "cluster_id",
			Value: c.cluster.id,
		},
		metrix.Label{
			Key:   "cluster_name",
			Value: c.cluster.name,
		},
	)...)
}
