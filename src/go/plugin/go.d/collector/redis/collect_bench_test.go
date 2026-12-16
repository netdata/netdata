// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// A collection is linear in the size of the INFO reply. Commands and databases must not cost more allocations than the
// growth of the slices and the map that hold them.
func BenchmarkCollector_Collect(b *testing.B) {
	garnet := newMockGarnet(b)
	garnet.info["all"] = strings.ReplaceAll(garnet.info["all"], "monitor_task:disabled", "monitor_task:enabled")

	for name, client := range map[string]*mockClient{
		"Redis":   newMockClient(readTestdata(b, "v6.0.9/info_all.txt")),
		"Kvrocks": newMockClient(readTestdata(b, "kvrocks/info_all.txt")),
		"Garnet":  garnet,
	} {
		b.Run(name, func(b *testing.B) {
			c := newTestCollector(client)
			store, ok := metrix.AsCycleManagedStore(c.MetricStore())
			require.True(b, ok)
			cycle := store.CycleController()
			collect := func() {
				client.calls = client.calls[:0]
				cycle.BeginCycle()
				if err := c.Collect(b.Context()); err != nil {
					b.Fatal(err)
				}
				if err := cycle.CommitCycleSuccess(); err != nil {
					b.Fatal(err)
				}
			}
			collect() // creates the metrics of commands and databases

			b.ReportAllocs()
			for b.Loop() {
				collect()
			}
		})
	}
}
