// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import (
	"context"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
)

type destinationGroup struct {
	kind   string
	filter matcher.Matcher
	limit  int
	active map[string]activeDestination
}

type activeDestination struct {
	metrics *destinationMetrics
	stats   stats
}

func (c *Collector) refresh(ctx context.Context) error {
	var qs queues
	if err := c.fetch(ctx, "queues", &qs); err != nil {
		return err
	}
	var ts topics
	if err := c.fetch(ctx, "topics", &ts); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Only a complete inventory can release a destination's slot.
	c.updateDestinations(&c.queues, qs.Items)
	c.updateDestinations(&c.topics, ts.Items)
	return nil
}

func (c *Collector) updateDestinations(group *destinationGroup, items []destination) {
	// Reserve slots for returning matches before admitting new ones in broker order.
	next := make(map[string]activeDestination, len(group.active))
	matched := items[:0]
	for _, item := range items {
		if strings.Contains(item.Name, "Advisory") || !group.filter.MatchString(item.Name) {
			continue
		}
		if group.kind == "topic" {
			// topics.jsp appends one space. Keep the original name for filtering.
			item.Name = strings.TrimSuffix(item.Name, " ")
		}
		matched = append(matched, item)
		if prev, ok := group.active[item.Name]; ok {
			next[item.Name] = prev
		}
	}

	skipped := 0
	for _, item := range matched {
		d, ok := next[item.Name]
		if !ok {
			if group.limit != 0 && len(next) >= group.limit {
				skipped++
				continue
			}
			d.metrics = newDestinationMetrics(c.meter, group.kind, item.Name)
		}
		d.stats = item.Stats
		next[item.Name] = d
	}
	group.active = next
	if skipped > 0 {
		c.Debugf("skipped %d %ss due to max_%ss limit (%d)", skipped, group.kind, group.kind, group.limit)
	}
}
