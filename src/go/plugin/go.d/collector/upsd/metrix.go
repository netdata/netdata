// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// readingVariables are the NUT variables charted as the UPS reports them. Each becomes the metric named after the
// variable with dots replaced by underscores.
var readingVariables = [...]readingVariable{
	{name: varUpsLoad},
	{name: varUpsTemperature},
	{name: varBatteryCharge, always: true},
	{name: varBatteryRuntime, always: true},
	{name: varBatteryVoltage},
	{name: varBatteryVoltageNominal},
	{name: varInputVoltage},
	{name: varInputVoltageNominal},
	{name: varInputCurrent},
	{name: varInputCurrentNominal},
	{name: varInputFrequency},
	{name: varInputFrequencyNominal},
	{name: varOutputVoltage},
	{name: varOutputVoltageNominal},
	{name: varOutputCurrent},
	{name: varOutputCurrentNominal},
	{name: varOutputFrequency},
	{name: varOutputFrequencyNominal},
}

type readingVariable struct {
	name string
	// always charts the reading for every UPS, also before or without the UPS reporting it.
	always bool
}

// statusFlags are the ups.status flags the status chart shows. Flags can be set together; the last field is set
// when any flag not listed here is.
var statusFlags = [...]string{
	"OL", "OB", "LB", "HB", "RB", "CHRG", "DISCHRG", "BYPASS", "CAL", "OFF", "OVER", "TRIM", "BOOST", "FSD", "other",
}

// Every metric is a MeasureSet gauge: a NaN field is a gap that keeps its chart, which a plain gauge cannot write.
type upsMetrics struct {
	meter       metrix.SnapshotMeter
	readings    [len(readingVariables)]metrix.SnapshotMeasureSetGauge
	outputPower metrix.SnapshotMeasureSetGauge
	status      metrix.SnapshotMeasureSetGauge
}

func newUPSMetrics(store metrix.CollectorStore) upsMetrics {
	meter := store.Write().SnapshotMeter("")
	value := metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{
		Name: "value",
	})

	m := upsMetrics{
		meter:       meter,
		outputPower: meter.MeasureSetGauge("ups_output_power", value),
	}
	for i, variable := range readingVariables {
		m.readings[i] = meter.MeasureSetGauge(strings.ReplaceAll(variable.name, ".", "_"), value)
	}
	fields := make([]metrix.MeasureFieldSpec, 0, len(statusFlags))
	for _, flag := range statusFlags {
		fields = append(fields, metrix.MeasureFieldSpec{
			Name: strings.ToLower(flag),
		})
	}
	m.status = meter.MeasureSetGauge("ups_status", metrix.WithMeasureSetFields(fields...))
	return m
}
