// SPDX-License-Identifier: GPL-3.0-or-later

package monit

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

var serviceStates = []string{"ok", "error", "initializing", "not_monitored"}

type monitMetrics struct {
	meter         metrix.SnapshotMeter
	uptime        metrix.SnapshotGauge
	serviceStatus metrix.StateSetInstrument
	points        map[string]metrix.StateSetPoint
}

func newMonitMetrics(store metrix.CollectorStore) monitMetrics {
	meter := store.Write().SnapshotMeter("")
	points := make(map[string]metrix.StateSetPoint, len(serviceStates))
	for _, state := range serviceStates {
		points[state] = metrix.StateSetPoint{
			States: map[string]bool{state: true},
		}
	}
	return monitMetrics{
		points: points,
		meter:  meter,
		uptime: meter.Gauge("uptime"),
		serviceStatus: meter.StateSet("service_check_status",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(serviceStates...),
		),
	}
}

// Each check in the current inventory reuses its labels until its name or the server hostname changes.
type serviceReading struct {
	name     string
	hostname string
	labels   metrix.LabelSet
	state    string
}

func (m *monitMetrics) newService(hostname, typ, name string) serviceReading {
	return serviceReading{
		name:     name,
		hostname: hostname,
		labels: m.meter.LabelSet(
			metrix.Label{Key: "server_hostname", Value: hostname},
			metrix.Label{Key: "service_check_type", Value: typ},
			metrix.Label{Key: "service_check_name", Value: name},
		),
	}
}
