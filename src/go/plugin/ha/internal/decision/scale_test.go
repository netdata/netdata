// SPDX-License-Identifier: GPL-3.0-or-later

package decision

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// BenchmarkEvaluateAtTheUnitLimit evaluates a member of three whose peers and itself each have the same 10,000
// units, the design limit of units per group.
func BenchmarkEvaluateAtTheUnitLimit(b *testing.B) {
	const units = 10000
	ids := make([]string, units)
	held := make([]AdvertisedUnit, units)
	for i := range units {
		ids[i] = fmt.Sprintf("target:%032x", i)
		held[i] = AdvertisedUnit{ID: ids[i], Collecting: i%2 == 0}
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	core, err := New(Config{Self: "c", HoldDown: 10 * time.Second}, 0, now)
	require.NoError(b, err)
	core.SetUnits(ids)
	peers := []Member{
		{ID: "a", Role: RoleActive, Epoch: 2, Units: held},
		{ID: "b", Role: RoleStandby, Epoch: 1, Units: held},
	}
	for b.Loop() {
		now = now.Add(time.Second)
		d := core.Evaluate(now, peers)
		if len(d.Units) != units {
			b.Fatalf("%d units decided", len(d.Units))
		}
	}
}
