// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) writeOverview(ov *apiOverview, labels metrix.LabelSet) {
	m.overview.ObserveFields(map[string]metrix.SampleValue{
		"ready":          float64(ov.QueueTotals.MessagesReady),
		"unacknowledged": float64(ov.QueueTotals.MessagesUnacknowledged),
		"channels":       float64(ov.ObjectTotals.Channels),
		"consumers":      float64(ov.ObjectTotals.Consumers),
		"connections":    float64(ov.ObjectTotals.Connections),
		"queues":         float64(ov.ObjectTotals.Queues),
		"exchanges":      float64(ov.ObjectTotals.Exchanges),
	}, labels)

	churn := ov.ChurnRates
	m.churn.ObserveTotalFields(map[string]metrix.SampleValue{
		"connection_created": float64(churn.ConnectionCreated),
		"connection_closed":  float64(churn.ConnectionClosed),
		"channel_created":    float64(churn.ChannelCreated),
		"channel_closed":     float64(churn.ChannelClosed),
		"queue_created":      float64(churn.QueueCreated),
		"queue_deleted":      float64(churn.QueueDeleted),
		"queue_declared":     float64(churn.QueueDeclared),
	}, labels)

	totals := messageStatValues(&ov.MessageStats)
	totals["publish_in"] = float64(ov.MessageStats.PublishIn)
	totals["publish_out"] = float64(ov.MessageStats.PublishOut)
	totals["deliver_no_ack"] = float64(ov.MessageStats.DeliverNoAck)
	totals["get_empty"] = float64(ov.MessageStats.GetEmpty)
	totals["deliver_get"] = float64(ov.MessageStats.DeliverGet)
	m.messages.ObserveTotalFields(totals, labels)
}

func (c *Collector) writeNodes(nodes []apiNode, mode pollMode) {
	for i := range nodes {
		n := &nodes[i]
		node := metrix.Label{
			Key:   "node",
			Value: n.Name,
		}
		if e := c.track(&c.metrics.nodes, mode, []metrix.Label{node}); e != nil {
			c.metrics.nodes.gauge.ObserveFields(nodeValues(n), e.labels)
		}
		// A node that is not running has no OS process and no cluster links to chart.
		if n.OsPid == "" {
			continue
		}

		for _, link := range n.ClusterLinks {
			identity := []metrix.Label{node, {Key: "peer", Value: link.Name}}
			if e := c.track(&c.metrics.peers, mode, identity); e != nil {
				c.metrics.peers.gauge.ObserveFields(map[string]metrix.SampleValue{
					"received": float64(link.RecvBytes),
					"sent":     float64(link.SendBytes),
				}, e.labels)
			}
		}
	}
}

func nodeValues(n *apiNode) map[string]metrix.SampleValue {
	values := map[string]metrix.SampleValue{
		"partition_clear":    flag(len(n.Partitions) == 0),
		"partition_detected": flag(len(n.Partitions) > 0),
		"mem_clear":          flag(!n.MemAlarm),
		"mem_triggered":      flag(n.MemAlarm),
		"disk_clear":         flag(!n.DiskFreeAlarm),
		"disk_triggered":     flag(n.DiskFreeAlarm),
		"fds":                float64(n.FDUsed),
		"sockets":            float64(n.SocketsUsed),
		"procs":              float64(n.ProcUsed),
		"run_queue":          float64(n.RunQueue),
		"memory":             float64(n.MemUsed),
		"disk_free":          float64(n.DiskFree),
		"uptime":             float64(n.Uptime / 1000),
	}
	// Without an OS process RabbitMQ reports availability but no resource or alarm readings.
	if n.OsPid == "" {
		for name := range values {
			values[name] = math.NaN()
		}
	}
	values["running"] = flag(n.Running)
	values["down"] = flag(!n.Running)
	return values
}

func (c *Collector) writeVhosts(vhosts []apiVhost, mode pollMode) {
	for i := range vhosts {
		v := &vhosts[i]
		e := c.track(&c.metrics.vhosts, mode, []metrix.Label{{Key: "vhost", Value: v.Name}})
		if e == nil {
			continue
		}

		values := messageStatValues(&v.MessageStats)
		status := vhostStatus(v)
		for _, state := range vhostStates {
			values[state] = flag(status == state)
		}
		values["ready"] = float64(v.MessagesReady)
		values["unacknowledged"] = float64(v.MessagesUnacknowledged)
		c.metrics.vhosts.gauge.ObserveFields(values, e.labels)
	}
}

// vhostStatus summarizes the state of a virtual host on its nodes as the management UI does:
// https://github.com/rabbitmq/rabbitmq-server/blob/c8394095990c2eb9e2f4b142e7816a653c9e5011/deps/rabbitmq_management/priv/www/js/formatters.js#L1058
func vhostStatus(v *apiVhost) string {
	var ok, nok int
	for _, state := range v.ClusterState {
		switch state {
		case "stopped", "nodedown":
			nok++
		case "running":
			ok++
		}
	}

	switch {
	case nok == 0:
		return "running"
	case ok == 0:
		return "stopped"
	default:
		return "partial"
	}
}

func (c *Collector) writeQueues(queues []apiQueue, mode pollMode) {
	for i := range queues {
		q := &queues[i]
		identity := []metrix.Label{
			{Key: "queue", Value: q.Name},
			{Key: "node", Value: q.Node},
			{Key: "vhost", Value: q.Vhost},
		}
		e := c.track(&c.metrics.queues, mode, identity, metrix.Label{
			Key:   "type",
			Value: q.Type,
		})
		if e == nil {
			continue
		}

		values := messageStatValues(&q.MessageStats)
		status := queueStatus(q)
		for _, state := range queueStates {
			values[state] = flag(status == state)
		}
		values["ready"] = float64(q.MessagesReady)
		values["unacknowledged"] = float64(q.MessagesUnacknowledged)
		values["paged_out"] = float64(q.MessagesPagedOut)
		values["persistent"] = float64(q.MessagesPersistent)
		c.metrics.queues.gauge.ObserveFields(values, e.labels)
	}
}

// queueStatus gives idle_since precedence over the reported state, as the management UI does.
func queueStatus(q *apiQueue) string {
	if q.IdleSince != nil {
		return "idle"
	}
	return q.State
}

// messageStatValues returns the totals of messageStatFields.
func messageStatValues(stats *apiMessageStats) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"ack":               float64(stats.Ack),
		"confirm":           float64(stats.Confirm),
		"deliver":           float64(stats.Deliver),
		"get":               float64(stats.Get),
		"get_no_ack":        float64(stats.GetNoAck),
		"publish":           float64(stats.Publish),
		"redeliver":         float64(stats.Redeliver),
		"return_unroutable": float64(stats.ReturnUnroutable),
	}
}

func flag(active bool) float64 {
	if active {
		return 1
	}
	return 0
}
