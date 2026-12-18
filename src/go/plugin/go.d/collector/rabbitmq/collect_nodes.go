// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) collectNodes(nodes []apiNodeResp, mode pollMode) {
	for i := range nodes {
		n := &nodes[i]
		node := metrix.Label{
			Key:   "node",
			Value: n.Name,
		}
		if item := c.track(&c.metrics.nodes, mode, []metrix.Label{node}); item != nil {
			c.metrics.nodes.gauge.ObserveFields(n.values(), item.labels)
		}
		if n.OsPid == "" {
			continue
		}

		for _, peer := range n.ClusterLinks {
			identity := []metrix.Label{node, {Key: "peer", Value: peer.Name}}
			item := c.track(&c.metrics.peers, mode, identity)
			if item != nil {
				c.metrics.peers.gauge.ObserveFields(map[string]metrix.SampleValue{
					"received": float64(peer.RecvBytes),
					"sent":     float64(peer.SendBytes),
				}, item.labels)
			}
		}
	}
}

func (n *apiNodeResp) values() map[string]metrix.SampleValue {
	fields := map[string]metrix.SampleValue{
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
		for name := range fields {
			fields[name] = math.NaN()
		}
	}
	fields["running"] = flag(n.Running)
	fields["down"] = flag(!n.Running)
	return fields
}
