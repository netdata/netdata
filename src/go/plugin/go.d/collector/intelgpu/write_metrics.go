// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package intelgpu

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// precision keeps two decimals of every value. The charts divide by it.
const precision = 100

func (c *Collector) writeSample(sample *gpuSample) {
	c.mx.frequency.Observe(sample.Frequency.Actual * precision)
	c.mx.gpuPower.Observe(sample.Power.GPU * precision)
	c.mx.packagePower.Observe(sample.Power.Package * precision)

	for name, metric := range c.engines {
		busy := math.NaN() // unlike zero, which is an idle engine
		if engine, ok := sample.Engines[name]; ok {
			busy = engine.Busy * precision
		}
		metric.ObserveFields(map[string]metrix.SampleValue{
			"busy": busy,
		})
	}
}
