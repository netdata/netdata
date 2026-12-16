// SPDX-License-Identifier: GPL-3.0-or-later

package intelgpu

import "strings"

// Keep the hardware engine identities for the lifetime of the job.
func (m *gpuMetrics) discoverEngines(stats *gpuSummaryStats) {
	for name := range stats.Engines {
		if _, ok := m.engines[name]; ok {
			continue
		}
		m.engines[name] = m.engineBusy.WithLabelValues(name, engineClassName(name))
	}
}

func engineClassName(engine string) string {
	// https://gitlab.freedesktop.org/drm/igt-gpu-tools/-/blob/master/tools/intel_gpu_top.c#L431
	engines := []string{"Render/3D", "Blitter", "VideoEnhance", "Video", "Compute"}
	for _, name := range engines {
		if strings.HasPrefix(engine, name) {
			return name
		}
	}
	return "unknown"
}
