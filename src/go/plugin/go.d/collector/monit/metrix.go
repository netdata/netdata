// SPDX-License-Identifier: GPL-3.0-or-later

package monit

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type metrics struct {
	meter         metrix.SnapshotMeter
	uptime        metrix.SnapshotGauge
	serviceStatus metrix.StateSetInstrument
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		meter:  meter,
		uptime: meter.Gauge("uptime"),
		serviceStatus: meter.StateSet(
			"service_check_status",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(serviceStatuses...),
		),
	}
}
