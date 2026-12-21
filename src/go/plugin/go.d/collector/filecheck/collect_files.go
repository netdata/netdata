// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func collectFile(file pathMetrics, now time.Time) {
	fi := file.stat()
	if fi == nil {
		return
	}

	// A literal path can exist with the wrong type. Keep its charts with gaps.
	age, size := math.NaN(), math.NaN()
	if fi.Mode().IsRegular() {
		age, size = modificationAge(now, fi), float64(fi.Size())
	}
	file.readings.ObservePoint(metrix.MeasureSetPoint{Values: []float64{age, size}})
}
