// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestInstalledMemoryRejectsOverflow(t *testing.T) {
	assert.Empty(t, installedMemory([]map[string]any{{"capacity": uint64(math.MaxUint64)}, {"capacity": uint64(1)}}))
}
