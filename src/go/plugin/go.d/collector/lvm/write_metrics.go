// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writePoolUsage observes the usage of one pool. A field without a reading is a gap: its chart stays and shows no
// value.
func writePoolUsage(gauge metrix.SnapshotMeasureSetGauge, usage poolUsage) {
	gauge.ObservePoint(metrix.MeasureSetPoint{
		Values: []metrix.SampleValue{
			percentHundredths(usage.data),
			percentHundredths(usage.metadata),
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
