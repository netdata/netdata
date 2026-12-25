// SPDX-License-Identifier: GPL-3.0-or-later

package chrony

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// Indexed by the protocol's leap indicator, in wire order.
var leapStates = [...]string{"normal", "insert_second", "delete_second", "unsynchronised"}

type metrics struct {
	tracking   metrix.SnapshotMeasureSetGauge
	leapStatus metrix.StateSetInstrument
	activity   metrix.SnapshotMeasureSetGauge
	packets    metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	measureSet := func(name string, fields ...string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}

	return metrics{
		tracking: measureSet("tracking",
			"stratum", "current_correction", "root_delay", "root_dispersion", "last_offset", "rms_offset",
			"frequency", "residual_frequency", "skew", "update_interval", "ref_measurement_time"),
		leapStatus: meter.StateSet("leap_status", metrix.WithStateSetStates(leapStates[:]...)),
		activity:   measureSet("activity", "online", "offline", "burst_online", "burst_offline", "unresolved"),
		// Counters cannot represent a missing total. The charts apply the incremental algorithm.
		packets: measureSet("packets", "ntp_received", "ntp_dropped", "command_received", "command_dropped"),
	}
}
