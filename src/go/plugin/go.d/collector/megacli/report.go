// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

import (
	"math"
	"strconv"
	"strings"
)

// raidReport is what MegaCLI reported in one poll. Looking up a drive or a BBU it does not
// contain gives the zero value, which has no readings.
type raidReport struct {
	adapters map[string]*adapterInfo // by adapter number, only adapters with physical drives
	drives   map[driveID]driveInfo   // once even if several virtual drives share the drive
	bbus     map[string]bbuInfo      // by adapter number
}

func newRAIDReport(adapters map[string]*adapterInfo, bbus map[string]*bbuInfo) *raidReport {
	report := &raidReport{
		adapters: make(map[string]*adapterInfo),
		drives:   make(map[driveID]driveInfo),
		bbus:     make(map[string]bbuInfo),
	}
	for number, adapter := range adapters {
		if len(adapter.drives) > 0 {
			report.adapters[number] = adapter
		}
		for _, drive := range adapter.drives {
			if id, ok := drive.id(); ok {
				report.drives[id] = *drive
			}
		}
	}
	for number, bbu := range bbus {
		report.bbus[number] = *bbu
	}
	return report
}

func (r *raidReport) hasBBUReadings() bool {
	for _, bbu := range r.bbus {
		if bbu.hasReadings() {
			return true
		}
	}
	return false
}

// cutField splits a line such as "Slot Number: 2" into its name and value.
func cutField(line string) (name, value string) {
	name, value, _ = strings.Cut(line, ":")
	return strings.TrimSpace(name), strings.TrimSpace(value)
}

// parseReading returns the number in a value such as "71 %", or NaN if there is none.
func parseReading(value string) float64 {
	number, _, _ := strings.Cut(value, " ")
	v, err := strconv.ParseInt(number, 10, 64)
	if err != nil {
		return math.NaN()
	}
	return float64(v)
}
