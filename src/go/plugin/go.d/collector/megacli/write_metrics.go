// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writeMetrics writes the readings of all tracked hardware, with gaps for what the report lacks.
func (c *Collector) writeMetrics(report *raidReport) {
	for number, labels := range c.hardware.adapters {
		c.metrics.writeAdapter(labels, report.adapters[number])
	}
	for id, labels := range c.hardware.drives {
		c.metrics.writeDrive(labels, report.drives[id])
	}
	for adapterNumber, tracked := range c.hardware.bbus {
		bbu := report.bbus[adapterNumber]
		c.metrics.writeBBU(tracked.labels, bbu)
		if tracked.hasCapacity {
			c.metrics.writeBBUCapacity(tracked.labels, bbu)
		}
	}
}

// writeAdapter takes nil for an adapter missing from the report. An unknown state has no dimension
// and leaves all of them at zero.
func (m *raidMetrics) writeAdapter(labels metrix.LabelSet, adapter *adapterInfo) {
	inState := func(state virtualDriveState) metrix.SampleValue {
		switch {
		case adapter == nil:
			return math.NaN()
		case adapter.state == state:
			return 1
		default:
			return 0
		}
	}
	m.adapterHealth.ObserveFields(map[string]metrix.SampleValue{
		"optimal":            inState(stateOptimal),
		"degraded":           inState(stateDegraded),
		"partially_degraded": inState(statePartiallyDegraded),
		"failed":             inState(stateFailed),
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
