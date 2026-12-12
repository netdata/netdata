// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

// largestUnits returns MaxUnits units of the longest IDs, each with a node: the largest list a member advertises.
func largestUnits() ([]decision.AdvertisedUnit, map[string]NodeID) {
	units := make([]decision.AdvertisedUnit, 0, MaxUnits)
	nodes := make(map[string]NodeID, MaxUnits)
	for i := range MaxUnits {
		id := fmt.Sprintf("%05d", i)
		id += strings.Repeat("u", maxString-len(id))
		units = append(units, decision.AdvertisedUnit{ID: id, Collecting: i%2 == 0})
		nodes[id] = NodeID{0: 1, 14: byte(i >> 8), 15: byte(i)}
	}
	return units, nodes
}

// The largest unit list reaches a peer over the encrypted transport. The time is logged as the measurement of the
// limit, compared in the plugin's ARCHITECTURE.md with the default failure timeout (5 s); the wait is not that bound,
// so a loaded test runner does not fail it.
func TestLargestUnitListExchange(t *testing.T) {
	g := newTestGroup(t, "g", "a", "b")
	g.startAll(t)
	g.waitFormed(t)

	units, nodes := largestUnits()
	b, _, _, err := encodeUnitList(unitList{Member: "a", Units: units, Nodes: nodes})
	require.NoError(t, err)

	start := time.Now()
	require.NoError(t, g.members["a"].Advertise(decision.Member{ID: "a", Role: decision.RoleActive, Epoch: 1, Units: units}, nodes))
	g.waitViewOf(t, []string{"b"}, "the largest unit list reaches the peer", testWait, func(_ string, v View) bool {
		p, ok := peerByID(v, "a")
		return ok && p.UnitsCurrent && len(p.Advertised.Units) == MaxUnits
	})
	t.Logf("%d units, %d bytes, delivered and decoded in %v", MaxUnits, len(b), time.Since(start))
	p, _ := peerByID(g.members["b"].View(), "a")
	require.Equal(t, units, p.Advertised.Units)
	require.Equal(t, nodes, p.Nodes)
}

func BenchmarkLargestUnitListCodec(b *testing.B) {
	units, nodes := largestUnits()
	l := unitList{Member: "a", Units: units, Nodes: nodes}
	enc, _, _, err := encodeUnitList(l)
	require.NoError(b, err)
	b.Run("encode", func(b *testing.B) {
		b.SetBytes(int64(len(enc)))
		for b.Loop() {
			if _, _, _, err := encodeUnitList(l); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("decode", func(b *testing.B) {
		b.SetBytes(int64(len(enc)))
		for b.Loop() {
			if _, _, err := decodeUnitList(enc); err != nil {
				b.Fatal(err)
			}
		}
	})
}
