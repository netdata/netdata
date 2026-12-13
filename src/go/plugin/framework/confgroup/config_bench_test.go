// SPDX-License-Identifier: GPL-3.0-or-later

package confgroup

import "testing"

// BenchmarkConfig_ApplyDefaults measures defaults for a job without the high
// availability option. Allocations are the gate; ns/op is a
// development-machine trend only.
func BenchmarkConfig_ApplyDefaults(b *testing.B) {
	def := Default{UpdateEvery: 5, AutoDetectionRetry: 10, Priority: 70000}
	b.ReportAllocs()
	for b.Loop() {
		cfg := Config{"name": "job", "module": "module"}
		cfg.ApplyDefaults(def)
	}
}
