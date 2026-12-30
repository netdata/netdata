// SPDX-License-Identifier: GPL-3.0-or-later

package opcua

import (
	"time"

	"github.com/gopcua/opcua/id"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// serverStates are in the order of the ServerState enumeration (OPC UA Part 5, 12.6).
var serverStates = []string{
	"running", "failed", "no_configuration", "suspended", "shutdown", "test", "communication_fault", "unknown",
}

type serverMetrics struct {
	state            metrix.StateSetInstrument
	serviceLevel     metrix.SnapshotGauge
	sessions         metrix.SnapshotGauge
	rejected         metrix.SnapshotCounter
	rejectedSecurity metrix.SnapshotCounter
	certTimeLeft     metrix.SnapshotGauge
}

func newServerMetrics(store metrix.CollectorStore) *serverMetrics {
	meter := store.Write().SnapshotMeter("")
	return &serverMetrics{
		state:            meter.StateSet("server_state", metrix.WithStateSetStates(serverStates...)),
		serviceLevel:     meter.Gauge("service_level"),
		sessions:         meter.Gauge("sessions"),
		rejected:         meter.Counter("sessions_rejected"),
		rejectedSecurity: meter.Counter("sessions_rejected_security"),
		certTimeLeft:     meter.Gauge("server_certificate_time_left"),
	}
}

// write publishes what the server reported. Diagnostics are optional in OPC UA, and often turned off.
func (m *serverMetrics) write(r reading, now time.Time) {
	if state, ok := r.server[id.Server_ServerStatus_State]; ok {
		name := "unknown"
		if i := int(state); i >= 0 && i < len(serverStates) {
			name = serverStates[i]
		}
		m.state.ObserveStateSet(metrix.StateSetPoint{
			States: map[string]bool{name: true},
		})
	}
	if v, ok := r.server[id.Server_ServiceLevel]; ok {
		m.serviceLevel.Observe(v)
	}
	if v, ok := r.server[id.Server_ServerDiagnostics_ServerDiagnosticsSummary_CurrentSessionCount]; ok {
		m.sessions.Observe(v)
	}
	if v, ok := r.server[id.Server_ServerDiagnostics_ServerDiagnosticsSummary_RejectedSessionCount]; ok {
		m.rejected.ObserveTotal(v)
	}
	if v, ok := r.server[id.Server_ServerDiagnostics_ServerDiagnosticsSummary_SecurityRejectedSessionCount]; ok {
		m.rejectedSecurity.ObserveTotal(v)
	}
	if !r.certExpires.IsZero() {
		m.certTimeLeft.Observe(r.certExpires.Sub(now).Truncate(time.Second).Seconds())
	}
}

func serverCharts() charttpl.Group {
	var states []charttpl.Dimension
	for _, state := range serverStates {
		states = append(states, charttpl.Dimension{
			Selector: `server_state{server_state="` + state + `"}`,
			Name:     state,
		})
	}
	return charttpl.Group{
		Family: "Server",
		Metrics: []string{
			"server_state", "service_level", "sessions", "sessions_rejected", "sessions_rejected_security",
			"server_certificate_time_left",
		},
		Charts: []charttpl.Chart{
			{
				Title:      "Server State",
				Context:    "server_state",
				Units:      "state",
				Type:       "stacked",
				Dimensions: states,
			},
			{
				Title:   "Service Level",
				Context: "service_level",
				Units:   "level",
				Dimensions: []charttpl.Dimension{{
					Selector: "service_level",
					Name:     "level",
				}},
			},
			{
				Title:   "Open Sessions",
				Context: "sessions",
				Units:   "sessions",
				Dimensions: []charttpl.Dimension{{
					Selector: "sessions",
					Name:     "open",
				}},
			},
			{
				Title:   "Rejected Sessions",
				Context: "rejected_sessions",
				Units:   "sessions/s",
				Dimensions: []charttpl.Dimension{
					{
						Selector: "sessions_rejected",
						Name:     "all",
					},
					{
						Selector: "sessions_rejected_security",
						Name:     "security",
					},
				},
			},
			{
				Title:   "Time Until Server Certificate Expiration",
				Context: "server_certificate_expiration",
				Units:   "seconds",
				Dimensions: []charttpl.Dimension{{
					Selector: "server_certificate_time_left",
					Name:     "expiry",
				}},
			},
		},
	}
}
