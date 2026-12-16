// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

import (
	"math"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writeMetrics writes the readings of all tracked hardware, with gaps for what the report lacks.
func (c *Collector) writeMetrics(report *raidReport) {
	for number, labels := range c.hardware.adapters {
		c.metrics.writeAdapter(labels, report.adapters[number])
	}
	for wwn, labels := range c.hardware.drives {
		c.metrics.writeDrive(labels, report.drives[wwn])
	}
	for adapterNumber, tracked := range c.hardware.bbus {
		bbu := report.bbus[adapterNumber]
		c.metrics.writeBBU(tracked.labels, bbu)
		if tracked.hasCapacity {
			c.metrics.writeBBUCapacity(tracked.labels, bbu)
		}
	}
}

// writeAdapter takes nil for an adapter missing from the report. A state MegaCLI reports that has
// no dimension leaves all of them at zero.
func (m *raidMetrics) writeAdapter(labels metrix.LabelSet, adapter *adapterInfo) {
	inState := func(state string) metrix.SampleValue {
		switch {
		case adapter == nil:
			return math.NaN()
		case strings.EqualFold(adapter.state, state):
			return 1
		default:
			return 0
		}
	}
	m.adapterHealth.ObserveFields(map[string]metrix.SampleValue{
		"optimal":            inState("Optimal"),
		"degraded":           inState("Degraded"),
		"partially_degraded": inState("Partially Degraded"),
		"failed":             inState("Failed"),
	}, labels)
}

func (m *raidMetrics) writeDrive(labels metrix.LabelSet, drive driveInfo) {
	m.driveErrors.ObserveFields(map[string]metrix.SampleValue{
		"media_errors":        parseReading(drive.mediaErrors),
		"predictive_failures": parseReading(drive.predictiveFailures),
	}, labels)
}

func (m *raidMetrics) writeBBU(labels metrix.LabelSet, bbu bbuInfo) {
	m.bbu.ObserveFields(map[string]metrix.SampleValue{
		"charge":          parseReading(bbu.relativeCharge),
		"recharge_cycles": parseReading(bbu.cycleCount),
		"temperature":     parseReading(bbu.temperature),
	}, labels)
}

func (m *raidMetrics) writeBBUCapacity(labels metrix.LabelSet, bbu bbuInfo) {
	m.bbuCapacity.ObserveFields(map[string]metrix.SampleValue{
		"degradation": bbu.capacityDegradation(),
	}, labels)
}
