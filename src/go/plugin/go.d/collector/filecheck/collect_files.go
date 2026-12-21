// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) collectFile(file pathMetrics, now time.Time) {
	fi := c.statPath(file)
	if fi == nil {
		return
	}

	// A path listed without wildcards can be another kind of object: keep its charts, with gaps.
	mtimeAgo, size := math.NaN(), math.NaN()
	if fi.Mode().IsRegular() {
		mtimeAgo, size = modificationAge(now, fi), float64(fi.Size())
	}
	file.readings.ObservePoint(metrix.MeasureSetPoint{
		Values: []float64{mtimeAgo, size},
	})
}
