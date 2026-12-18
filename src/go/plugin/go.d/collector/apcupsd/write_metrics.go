// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) writeMetrics(report *statusReport) {
	c.metrics.status.ObserveStateSet(metrix.StateSetPoint{
		States: activeStatusFlags(report.status),
	})

	// A report with COMMLOST or SHUTTING DOWN can still list the last readings, which are stale.
	switch report.status {
	case "COMMLOST", "SHUTTING_DOWN":
		report = &statusReport{}
	}

	c.metrics.selftest.ObserveFields(selftestValues(report.selftest))
	c.metrics.readings.ObserveFields(c.readingValues(report))
}

// activeStatusFlags marks the known flags of a STATUS value. Unknown flags have no dimension.
func activeStatusFlags(status string) map[string]bool {
	active := make(map[string]bool)
	for flag := range strings.FieldsSeq(status) {
		if slices.Contains(statusFlags, flag) {
			active[flag] = true
		}
	}
	return active
}

// selftestValues sets the reported code to 1 and the others to 0. An unknown code sets them all to 0, and no
// result leaves gaps.
func selftestValues(result string) map[string]metrix.SampleValue {
	values := make(map[string]metrix.SampleValue, len(selftestResults))
	for _, code := range selftestResults {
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

// readingValues scales the readings to integers, mostly in hundredths. A missing reading is NaN.
func (c *Collector) readingValues(report *statusReport) map[string]metrix.SampleValue {
	// LOADPCT is a percentage, so NOMPOWER * LOADPCT is in hundredths of a watt.
	load := valueOrNaN(report.nompower) * valueOrNaN(report.loadpct)

	return map[string]metrix.SampleValue{
		"battery_charge":                    hundredths(report.bcharge),
		"battery_voltage":                   hundredths(report.battv),
		"battery_voltage_nominal":           hundredths(report.nombattv),
		"battery_seconds_since_replacement": c.batteryAge(report.battdate),
		"timeleft":                          integerSample(valueOrNaN(report.timeleft) * 60 * 100),
		"load_percent":                      hundredths(report.loadpct),
		"load":                              integerSample(load),
		"temperature":                       hundredths(report.itemp),
		"input_voltage":                     hundredths(report.linev),
		"input_voltage_min":                 hundredths(report.minlinev),
		"input_voltage_max":                 hundredths(report.maxlinev),
		"input_frequency":                   hundredths(report.linefreq),
		"output_voltage":                    hundredths(report.outputv),
	}
}

// batteryAge returns the whole seconds since midnight UTC of the battery replacement date.
func (c *Collector) batteryAge(battdate string) float64 {
	if battdate == "" {
		return math.NaN()
	}

	layout := "01/02/06"
	if strings.ContainsRune(battdate, '-') {
		layout = "2006-01-02"
	}
	date, err := time.Parse(layout, battdate)
	if err != nil {
		c.Debugf("failed to calculate time since battery replacement: %v", err)
		return math.NaN()
	}

	return math.Trunc(c.now().Sub(date).Seconds())
}

func valueOrNaN(v *float64) float64 {
	if v == nil {
		return math.NaN()
	}
	return *v
}

func hundredths(v *float64) float64 {
	return integerSample(valueOrNaN(v) * 100)
}

// integerSample truncates a value for the integer charts. A value out of the int64 range, infinities included,
// becomes NaN.
func integerSample(v float64) float64 {
	if v >= 1<<63 || v < -1<<63 {
		return math.NaN()
	}
	return math.Trunc(v)
}
