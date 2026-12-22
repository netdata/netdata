// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Several sections repeat the same names. Each field must come from its own section.
func TestParseBBUs(t *testing.T) {
	assert.Equal(t, map[string]*bbuInfo{
		"0": {
			batteryType:        "iBBU08",
			temperature:        "33 C",
			relativeCharge:     "71 %",
			cycleCount:         "4",
			fullChargeCapacity: "1365 mAh",
			designCapacity:     "1530 mAh",
		},
		"1": {
			batteryType: "CVPM02",
			temperature: "28 C",
		},
	}, parseBBUs([]byte(`BBU status for Adapter: 0

BatteryType: iBBU08
Voltage: 3922 mV
Temperature: 33 C
BBU Firmware Status:

  Temperature                             : OK

BBU GasGauge Status: 0x0100
  Relative State of Charge: 99 %
  Full Charge Capacity: 99 mAh

BBU Capacity Info for Adapter: 0

  Relative State of Charge: 71 %
  Absolute State of charge: 63 %
  Full Charge Capacity: 1365 mAh
  Cycle Count: 4

BBU Design Info for Adapter: 0

  Design Capacity: 1530 mAh
  Cycle Count: 99

BBU Properties for Adapter: 0

  Temperature: 99 C

BBU status for Adapter: 1

BatteryType: CVPM02
Temperature: 28 C

Exit Code: 0x00
`)))
}

func TestBBUInfo_CapacityDegradation(t *testing.T) {
	for name, tc := range map[string]struct {
		bbu  bbuInfo
		want float64
	}{
		"degraded": {
			bbu: bbuInfo{
				fullChargeCapacity: "1365 mAh",
				designCapacity:     "1530 mAh",
			},
			want: 10,
		},
		"above the design capacity": {
			bbu: bbuInfo{
				fullChargeCapacity: "1600 mAh",
				designCapacity:     "1500 mAh",
			},
			want: -6,
		},
		"no full charge capacity": {
			bbu: bbuInfo{
				designCapacity: "1530 mAh",
			},
			want: math.NaN(),
		},
		"zero full charge capacity": {
			bbu: bbuInfo{
				fullChargeCapacity: "0 mAh",
				designCapacity:     "1530 mAh",
			},
			want: math.NaN(),
		},
		"no design capacity": {
			bbu: bbuInfo{
				fullChargeCapacity: "1365 mAh",
			},
			want: math.NaN(),
		},
		"zero design capacity": {
			bbu: bbuInfo{
				fullChargeCapacity: "1365 mAh",
				designCapacity:     "0 mAh",
			},
			want: math.NaN(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			// InDelta treats two NaNs as equal.
			assert.InDelta(t, tc.want, tc.bbu.capacityDegradation(), 0)
		})
	}
}
