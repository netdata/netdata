// SPDX-License-Identifier: GPL-3.0-or-later

package monit

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

func (m *metrics) write(server *serverStatus, services map[chartKey]*serviceCheck) {
	m.uptime.Observe(float64(server.Uptime))

	for key, svc := range services {
		m.serviceStatus.ObserveStateSet(
			metrix.StateSetPoint{
				States: map[string]bool{svc.status(): true},
			},
			m.meter.LabelSet(
				metrix.Label{
					Key:   "server_hostname",
					Value: server.Hostname,
				},
				metrix.Label{
					Key:   "service_check_type",
					Value: key.typeName,
				},
				metrix.Label{
					Key:   "service_check_name",
					Value: svc.Name,
				},
			),
		)
	}
}
