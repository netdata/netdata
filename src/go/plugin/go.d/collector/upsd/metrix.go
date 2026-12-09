// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const varLoadUsage = "ups.load.usage"

var readingVariables = [...]string{
	varUpsLoad, varLoadUsage, varUpsTemperature,
	varBatteryCharge, varBatteryRuntime, varBatteryVoltage, varBatteryVoltageNominal,
	varInputVoltage, varInputVoltageNominal, varInputCurrent, varInputCurrentNominal, varInputFrequency, varInputFrequencyNominal,
	varOutputVoltage, varOutputVoltageNominal, varOutputCurrent, varOutputCurrentNominal, varOutputFrequency, varOutputFrequencyNominal,
}

// NUT flags can be active together. The final field collects unrecognized flags.
var upsStatuses = [...]string{"OL", "OB", "LB", "HB", "RB", "CHRG", "DISCHRG", "BYPASS", "CAL", "OFF", "OVER", "TRIM", "BOOST", "FSD", "other"}

type upsMetrics struct {
	meter    metrix.SnapshotMeter
	readings [len(readingVariables)]metrix.SnapshotMeasureSetGauge
	status   metrix.SnapshotMeasureSetGauge
}

func newUPSMetrics(store metrix.CollectorStore) upsMetrics {
	m := upsMetrics{meter: store.Write().SnapshotMeter("")}
	for i, variable := range readingVariables {
		name := strings.ReplaceAll(variable, ".", "_")
		m.readings[i] = m.meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{Name: "value"}))
	}
	var fields []metrix.MeasureFieldSpec
	for _, flag := range upsStatuses {
		fields = append(fields, metrix.MeasureFieldSpec{Name: strings.ToLower(flag)})
	}
	m.status = m.meter.MeasureSetGauge("ups_status", metrix.WithMeasureSetFields(fields...))
	return m
}

// Keep chart membership for the lifetime of the UPS, including when a driver temporarily omits a reading.
type unitCharts struct {
	labels [1]metrix.LabelSet
	known  [len(readingVariables)]bool
}

func (c *Collector) updateInventory(units []upsUnit) {
	next := make(map[string]*unitCharts, len(units))
	for _, ups := range units {
		charts := c.units[ups.name]
		if charts == nil {
			charts = &unitCharts{}
			charts.labels[0] = c.metrics.meter.LabelSet(
				metrix.Label{Key: "ups_name", Value: ups.name},
				metrix.Label{Key: "battery_type", Value: ups.vars[varBatteryType]},
				metrix.Label{Key: "device_model", Value: ups.vars[varDeviceModel]},
				metrix.Label{Key: "device_serial", Value: ups.vars[varDeviceSerial]},
				metrix.Label{Key: "device_manufacturer", Value: ups.vars[varDeviceMfr]},
				metrix.Label{Key: "device_type", Value: ups.vars[varDeviceType]},
			)
		}
		next[ups.name] = charts
		for i, variable := range readingVariables {
			charts.known[i] = charts.known[i] || ups.supportsChart(variable)
		}
	}
	c.units = next
}

func (ups upsUnit) supportsChart(variable string) bool {
	switch variable {
	case varBatteryCharge, varBatteryRuntime:
		return true
	case varLoadUsage:
		if _, ok := ups.vars[varUpsRealPower]; ok {
			return true
		}
		variable = varUpsLoad
	}
	_, ok := ups.vars[variable]
	return ok
}

func (c *Collector) observeUnits(units []upsUnit) {
	reading := metrix.MeasureSetPoint{Values: make([]float64, 1)}
	for _, ups := range units {
		charts := c.units[ups.name]
		for i, variable := range readingVariables {
			if charts.known[i] {
				reading.Values[0] = ups.reading(variable)
				c.metrics.readings[i].ObservePoint(reading, charts.labels[:]...)
			}
		}

		status, present := ups.vars[varUpsStatus]
		values := statusValues(status, present)
		c.metrics.status.ObservePoint(metrix.MeasureSetPoint{Values: values[:]}, charts.labels[:]...)
	}
}

func statusValues(status string, present bool) [len(upsStatuses)]float64 {
	var values [len(upsStatuses)]float64
	if !present {
		for i := range values {
			values[i] = math.NaN()
		}
		return values
	}
	for flag := range strings.FieldsSeq(status) {
		i := slices.Index(upsStatuses[:], flag)
		if i < 0 {
			i = len(values) - 1
		}
		values[i] = 1
	}
	return values
}

func (ups upsUnit) reading(variable string) float64 {
	if variable != varLoadUsage {
		return scaledReading(parseReading(ups.vars[variable]))
	}

	// Prefer a measured wattage. Some devices report only load and rated power.
	if s, ok := ups.vars[varUpsRealPower]; ok {
		return scaledReading(parseReading(s))
	}
	load := parseReading(ups.vars[varUpsLoad])
	rated := parseReading(ups.vars[varUpsRealPowerNominal])
	if rated == 0 {
		return math.NaN()
	}
	return scaledReading(load / 100 * rated)
}

// The wire dimensions use signed integers in hundredths. Unrepresentable values are gaps.
func scaledReading(v float64) float64 {
	raw := math.Trunc(v * varPrecision)
	if raw < math.MinInt64 || raw >= -float64(math.MinInt64) {
		return math.NaN()
	}
	return raw
}

func parseReading(s string) float64 {
	if s == "" {
		return math.NaN()
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(v, 0) {
		return math.NaN()
	}
	return v
}

func hasReadings(units []upsUnit) bool {
	for _, ups := range units {
		if _, ok := ups.vars[varUpsStatus]; ok {
			return true
		}
		if !math.IsNaN(scaledReading(parseReading(ups.vars[varUpsRealPowerNominal]))) {
			return true
		}
		for _, variable := range readingVariables {
			if !math.IsNaN(ups.reading(variable)) {
				return true
			}
		}
	}
	return false
}
