// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A store whose readers defer all index work until after the last commit
// exercises ordinary reconciliation on exactly the same stream of writes.
func TestCollectorIndexedScalarCommitsMatchGeneralPath(t *testing.T) {
	steps := []struct {
		id                      string
		total                   SampleValue
		abort, register, scoped bool
		indexed                 bool
	}{
		{id: "a", total: 8},
		{id: "a", total: 12, indexed: true}, // evict idle descriptor
		{id: "a", total: 19, abort: true},
		{id: "a", total: 2, indexed: true}, // reset after a failed attempt
		{id: "b", total: 4},                // replace one key without changing the count
		{id: "b", total: 7, indexed: true},
		{id: "b", total: 9, register: true},
		{id: "b", total: 12, indexed: true},
		{id: "b", total: 14, scoped: true},
		{id: "b", total: 15, scoped: true},
		{id: "b", total: 16},
		{id: "b", total: 17, indexed: true},
	}
	run := func(readDuringCollection bool) []Reader {
		store := NewCollectorStore(WithExpireAfterSuccessCycles(1), WithDescriptorGraceCycles(1))
		cc := cycleController(t, store)
		meter := store.Write().SnapshotMeter("svc")
		meter.Gauge("idle")
		total := meter.Counter("requests")
		added := store.Write().StatefulMeter("svc").Counter("added")
		var saved []Reader
		for i, step := range steps {
			cc.BeginCycle()
			if step.register {
				meter.Gauge("unused")
			}
			source := meter
			if step.scoped {
				source = meter.WithHostScope(HostScope{ScopeKey: "s", GUID: "guid-s", Hostname: "host-s"})
			}
			source.WithLabels(Label{Key: "id", Value: step.id}).Gauge("load").Observe(SampleValue(i))
			total.ObserveTotal(step.total)
			added.Add(2)
			if step.abort {
				cc.AbortCycle()
			} else {
				require.NoError(t, cc.CommitCycleSuccess())
			}
			fresh := store.Read(ReadFlatten())
			raw := store.Read(ReadRaw(), ReadFlatten())
			snap := raw.(*collectorReader).snap
			require.Equalf(t, readDuringCollection && step.indexed, snap.collector.exactOrder != nil, "step %d", i)
			if readDuringCollection {
				raw.HostScopes()
			}
			saved = append(saved, fresh, raw)
		}
		return saved
	}
	indexed, general := run(true), run(false)
	assert.Equal(t, uint64(1), indexed[2].CollectMeta().EvictedDescriptors)
	for i, want := range general {
		got := indexed[i]
		assert.Equalf(t, dumpFlattenedReader(want, want.(*collectorReader).snap.series),
			dumpFlattenedReader(got, got.(*collectorReader).snap.series), "step %d raw %t", i/2, i%2 == 1)
	}
}
