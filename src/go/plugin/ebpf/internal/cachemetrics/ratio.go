// SPDX-License-Identifier: GPL-3.0-or-later

// Package cachemetrics provides calculations shared by the cache collectors.
package cachemetrics

import "math/bits"

// HitRatio returns the whole percentage of accesses that hit the cache.
// Each collector supplies its own idle value when there were no accesses.
func HitRatio(accesses, misses uint64, idle int) int {
	if accesses == 0 {
		return idle
	}
	hits := accesses - min(misses, accesses)
	hi, lo := bits.Mul64(hits, 100)
	percent, _ := bits.Div64(hi, lo, accesses)
	return int(percent)
}
