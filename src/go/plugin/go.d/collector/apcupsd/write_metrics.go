// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) writeMetrics(st *apcupsdStatus) {
	// STATUS can include several flags. Unknown flags have no dimension.
	active := make(map[string]bool)
	for flag := range strings.FieldsSeq(st.status) {
		if slices.Contains(upsStatuses, flag) {
			active[flag] = true
		}
	}
	c.metrics.status.ObserveStateSet(metrix.StateSetPoint{
		States: active,
	})

	// These reports carry only status, even if the daemon includes old readings.
	switch st.status {
	case "COMMLOST", "SHUTTING_DOWN":
		st = &apcupsdStatus{}
	}
	c.metrics.selftest.ObserveFields(selftestValues(st.selftest))

	// LOADPCT is a percentage, so NOMPOWER * LOADPCT gives hundredths of a watt.
	load := reading(st.nompower) * reading(st.loadpct)
	c.metrics.readings.ObserveFields(map[string]metrix.SampleValue{
		"battery_charge":                    hundredths(st.bcharge),
		"battery_voltage":                   hundredths(st.battv),
		"battery_voltage_nominal":           hundredths(st.nombattv),
		"battery_seconds_since_replacement": c.batteryAgeSeconds(st.battdate),
		"timeleft":                          integerSample(reading(st.timeleft) * 60 * 100),
		"load_percent":                      hundredths(st.loadpct),
		"load":                              integerSample(load),
		"temperature":                       hundredths(st.itemp),
		"input_voltage":                     hundredths(st.linev),
		"input_voltage_min":                 hundredths(st.minlinev),
		"input_voltage_max":                 hundredths(st.maxlinev),
		"input_frequency":                   hundredths(st.linefreq),
		"output_voltage":                    hundredths(st.outputv),
	})
}

// An absent self-test leaves gaps. An unrecognized result sets all known codes to zero.
func selftestValues(result string) map[string]metrix.SampleValue {
	values := make(map[string]metrix.SampleValue, len(upsSelftestStatuses))
	for _, code := range upsSelftestStatuses {
		switch result {
		case "":
			values[code] = math.NaN()
		case code:
			values[code] = 1
		default:
			values[code] = 0
		}
	}
	return values
}

func (c *Collector) batteryAgeSeconds(value string) float64 {
	if value == "" {
		return math.NaN()
	}
	layout := "01/02/06"
	if strings.ContainsRune(value, '-') {
		layout = "2006-01-02"
	}
	date, err := time.Parse(layout, value)
	if err != nil {
		c.Debugf("failed to calculate time since battery replacement: %v", err)
		return math.NaN()
	}
	return math.Trunc(time.Since(date).Seconds())
}

// Snapshot MeasureSet gauges keep all static dimensions present, with NaN for missing measurements.
func reading(v *float64) float64 {
	if v == nil {
		return math.NaN()
	}
	return *v
}

func hundredths(v *float64) float64 {
	return integerSample(reading(v) * 100)
}

// The charts use integer samples. Unrepresentable values, including infinities, leave a gap.
func integerSample(v float64) float64 {
	if v >= 1<<63 || v < -1<<63 {
		return math.NaN()
	}
	return math.Trunc(v)
}
