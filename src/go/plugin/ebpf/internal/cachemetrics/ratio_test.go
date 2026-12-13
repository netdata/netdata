// SPDX-License-Identifier: GPL-3.0-or-later

package cachemetrics

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHitRatioAtUint64Limit(t *testing.T) {
	assert.Equal(t, 100, HitRatio(math.MaxUint64, 0, 0))
	assert.Equal(t, 99, HitRatio(math.MaxUint64, 1, 0))
}
