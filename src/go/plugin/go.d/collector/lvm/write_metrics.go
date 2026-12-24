// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package lvm

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// write observes the status of one pool. A usage without a reading is a gap: its chart stays and shows no value.
func (m *poolMetrics) write(status poolStatus) {
	m.lastState = status.state
	m.state.Enable(string(status.state))
	m.usage.ObservePoint(metrix.MeasureSetPoint{
		Values: []metrix.SampleValue{
			percentHundredths(status.data),
			percentHundredths(status.metadata),
		},
	})
}

// percentHundredths returns a percentage as the integer hundredths that both dimensions in charts.yaml divide by 100.
// It rounds, so the charts show exactly the two decimals that lvs prints.
func percentHundredths(percent *float64) float64 {
	if percent == nil {
		return math.NaN()
	}
	return math.Round(*percent * 100)
}
