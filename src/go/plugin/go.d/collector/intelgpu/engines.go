// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package intelgpu

import "strings"

// trackEngines registers the engines that appear for the first time. They stay registered until the job stops, so an
// engine missing from a sample leaves a gap in its chart.
func (c *Collector) trackEngines(sample *gpuSample) {
	for name := range sample.Engines {
		if _, ok := c.engines[name]; !ok {
			c.engines[name] = c.mx.engine.WithLabelValues(name, engineClass(name))
		}
	}
}

// engineClass returns the class of an engine name. intel_gpu_top reports one engine per class ("Video"), and before
// version 1.28 each physical engine ("Video/0").
func engineClass(engine string) string {
	for _, class := range []string{"Render/3D", "Blitter", "Video", "VideoEnhance", "Compute"} {
		if engine == class || strings.HasPrefix(engine, class+"/") {
			return class
		}
	}
	return "unknown"
}
