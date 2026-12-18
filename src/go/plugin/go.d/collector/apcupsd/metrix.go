// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// statusFlags are the STATUS flags with a dimension. Several can be active at once.
var statusFlags = []string{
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

// selftestResults are the SELFTEST result codes with a dimension.
var selftestResults = []string{
	"NO",
	"NG",
	"WN",
	"IP",
	"OK",
	"BT",
	"UNK",
}

// readingFields are the numeric readings, in the units and scale that readingValues gives them.
var readingFields = []string{
	"battery_charge",
	"battery_voltage",
	"battery_voltage_nominal",
	"battery_seconds_since_replacement",
	"timeleft",
	"load_percent",
	"load",
	"temperature",
	"input_voltage",
	"input_voltage_min",
	"input_voltage_max",
	"input_frequency",
	"output_voltage",
}

type upsMetrics struct {
	status   metrix.StateSetInstrument
	selftest metrix.SnapshotMeasureSetGauge
	readings metrix.SnapshotMeasureSetGauge
}

func newUPSMetrics(store metrix.CollectorStore) upsMetrics {
	meter := store.Write().SnapshotMeter("")
	return upsMetrics{
		status: meter.StateSet(
			"ups_status",
			metrix.WithStateSetStates(statusFlags...),
			metrix.WithStateSetMode(metrix.ModeBitSet),
		),
		selftest: newMeasureSet(meter, "selftest", selftestResults),
		readings: newMeasureSet(meter, "ups", readingFields),
	}
}

// newMeasureSet keeps every field present in each cycle: a field without a value is NaN, a gap in its chart.
func newMeasureSet(meter metrix.SnapshotMeter, name string, fields []string) metrix.SnapshotMeasureSetGauge {
	specs := make([]metrix.MeasureFieldSpec, len(fields))
	for i, field := range fields {
		specs[i].Name = field
	}
	return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
}
