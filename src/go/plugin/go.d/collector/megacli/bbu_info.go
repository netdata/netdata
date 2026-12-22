// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

import (
	"math"
	"strings"
)

// bbuInfo is the battery backup unit of one adapter in the output of megacli-battery-info (-AdpBbuCmd).
type bbuInfo struct {
	batteryType        string
	temperature        string
	relativeCharge     string
	cycleCount         string
	fullChargeCapacity string
	designCapacity     string
}

// parseBBUs returns the BBUs by adapter number.
func parseBBUs(output []byte) map[string]*bbuInfo {
	bbus := make(map[string]*bbuInfo)
	var bbu *bbuInfo
	var section string

	for line := range strings.Lines(string(output)) {
		name, value := cutField(line)
		switch name {
		case "BBU status for Adapter":
			section = name
			bbu = bbus[value]
			if bbu == nil {
				bbu = &bbuInfo{}
				bbus[value] = bbu
			}
		case "BBU Firmware Status",
			"BBU GasGauge Status",
			"BBU Capacity Info for Adapter",
			"BBU Design Info for Adapter",
			"BBU Properties for Adapter":
			section = name
		default:
			if bbu != nil {
				bbu.setField(section, name, value)
			}
		}
	}
	return bbus
}

// setField takes each field from one section: several sections repeat the same names.
func (b *bbuInfo) setField(section, name, value string) {
	switch section {
	case "BBU status for Adapter":
		switch name {
		case "BatteryType":
			b.batteryType = value
		case "Temperature":
			b.temperature = value
		}
	case "BBU Capacity Info for Adapter":
		switch name {
		case "Relative State of Charge":
			b.relativeCharge = value
		case "Cycle Count":
			b.cycleCount = value
		case "Full Charge Capacity":
			b.fullChargeCapacity = value
		}
	case "BBU Design Info for Adapter":
		if name == "Design Capacity" {
			b.designCapacity = value
		}
	}
}

// capacityDegradation returns the percentage of the design capacity that a full charge no longer
// reaches, or NaN if either capacity is unknown.
func (b bbuInfo) capacityDegradation() float64 {
	fullCharge, design := parseReading(b.fullChargeCapacity), parseReading(b.designCapacity)
	if fullCharge == 0 || design == 0 {
		return math.NaN()
	}
	return math.Trunc(100 - fullCharge/design*100)
}

func (b bbuInfo) hasReadings() bool {
	for _, reading := range []float64{
		parseReading(b.temperature),
		parseReading(b.relativeCharge),
		parseReading(b.cycleCount),
		b.capacityDegradation(),
	} {
		if !math.IsNaN(reading) {
			return true
		}
	}
	return false
}
