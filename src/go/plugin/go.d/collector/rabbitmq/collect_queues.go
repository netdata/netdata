// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

func (c *Collector) collectQueues(queues []apiQueueResp, mode pollMode) {
	for i := range queues {
		q := &queues[i]
		identity := []metrix.Label{
			{Key: "queue", Value: q.Name},
			{Key: "vhost", Value: q.Vhost},
			{Key: "node", Value: q.Node},
		}
		item := c.track(&c.metrics.queues, mode, identity, metrix.Label{
			Key:   "type",
			Value: q.Type,
		})
		if item == nil {
			continue
		}

		// RabbitMQ's management UI gives idle_since precedence over the reported state.
		status := q.State
		if q.IdleSince != nil {
			status = "idle"
		}
		fields := q.MessageStats.counters()
		for _, state := range []string{"running", "down", "idle", "crashed", "stopped", "minority", "terminated"} {
			fields[state] = flag(status == state)
		}
		fields["ready"] = float64(q.MessagesReady)
		fields["unacknowledged"] = float64(q.MessagesUnacknowledged)
		fields["paged_out"] = float64(q.MessagesPagedOut)
		fields["persistent"] = float64(q.MessagesPersistent)
		c.metrics.queues.gauge.ObserveFields(fields, item.labels)
	}
}
