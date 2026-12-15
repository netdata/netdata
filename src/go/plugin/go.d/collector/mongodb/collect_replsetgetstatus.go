// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// https://www.mongodb.com/docs/manual/reference/replica-states/#replica-set-member-states
var memberStates = [...]string{
	0: "startup", 1: "primary", 2: "secondary", 3: "recovering", 5: "startup2",
	6: "unknown", 7: "arbiter", 8: "down", 9: "rollback", 10: "removed",
}

func (m *mongoMetrics) observeMembers(peerCharts map[string]bool, rs *documentReplSetStatus) {
	if rs == nil {
		// A missing response leaves even state and health unknown.
		for name, peer := range peerCharts {
			labels := m.meter.LabelSet(metrix.Label{Key: "repl_set_member", Value: name})
			m.member.ObservePoint(m.member.gap, labels)
			if peer {
				m.peer.ObservePoint(m.peer.gap, labels)
			}
		}
		return
	}
	for _, v := range rs.Members {
		labels := m.meter.LabelSet(metrix.Label{Key: "repl_set_member", Value: v.Name})
		values := map[string]float64{
			"replication_lag": float64(rs.Date.Sub(v.OptimeDate).Milliseconds()),
			"health_up":       flag(v.Health == 1),
			"health_down":     flag(v.Health == 0),
		}
		for code, name := range memberStates {
			if name != "" {
				values[name] = flag(v.State == code)
			}
		}
		m.member.ObserveFields(values, labels)
		if !peerCharts[v.Name] {
			continue
		}
		if v.Self != nil {
			m.peer.ObservePoint(m.peer.gap, labels)
			continue
		}
		heartbeat := math.NaN()
		if t := v.LastHeartbeatRecv; t != nil && !t.IsZero() {
			heartbeat = float64(rs.Date.Sub(*t).Milliseconds())
		}
		m.peer.ObserveFields(map[string]float64{
			"uptime":            float64(v.Uptime),
			"heartbeat_latency": heartbeat,
			"ping_rtt":          optional(v.PingMs),
		}, labels)
	}
}

func flag(ok bool) float64 {
	if ok {
		return 1
	}
	return 0
}
