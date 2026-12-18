// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

var upsStatuses = []string{
	"CAL",
	"TRIM",
	"BOOST",
	"ONLINE",
	"ONBATT",
	"OVERLOAD",
	"LOWBATT",
	"REPLACEBATT",
	"NOBATT",
	"SLAVE",
	"SLAVEDOWN",
	"COMMLOST",
	"SHUTTING_DOWN",
}

var upsSelftestStatuses = []string{
	"NO",
	"NG",
	"WN",
	"IP",
	"OK",
	"BT",
	"UNK",
}

type metrics struct {
	status   metrix.StateSetInstrument
	selftest metrix.SnapshotMeasureSetGauge
	readings metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	gauge := func(name string, fields ...string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}

	return metrics{
		status: meter.StateSet(
			"ups_status",
			metrix.WithStateSetStates(upsStatuses...),
			metrix.WithStateSetMode(metrix.ModeBitSet),
		),
		selftest: gauge("selftest", upsSelftestStatuses...),
		readings: gauge("ups", "battery_charge", "battery_voltage", "battery_voltage_nominal",
			"battery_seconds_since_replacement", "timeleft", "load_percent", "load", "temperature",
			"input_voltage", "input_voltage_min", "input_voltage_max", "input_frequency", "output_voltage"),
	}
}
