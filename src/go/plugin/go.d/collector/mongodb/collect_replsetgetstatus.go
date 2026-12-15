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

// The inventory follows the order of the successful status response. With no
// response, even a member's state and health are unavailable, not "down".
func (m *mongoMetrics) observeMembers(members []memberIdentity, rs *documentReplSetStatus) {
	for i, member := range members {
		labels := m.meter.LabelSet(metrix.Label{Key: "repl_set_member", Value: member.name})
		if rs == nil {
			m.member.ObservePoint(m.member.gap, labels)
			if !member.self {
				m.peer.ObservePoint(m.peer.gap, labels)
			}
			continue
		}
		v := rs.Members[i]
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
		if member.self {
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
