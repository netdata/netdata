// SPDX-License-Identifier: GPL-3.0-or-later

package pidtracker

import (
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrackerKeepsEventsAfterBaselineStamp(t *testing.T) {
	const pid, stamp = 17, 10
	output := &testOutput{}
	tracker := New(output, Sources{
		Task: func(uint32) taskidentity.Stat {
			return taskidentity.Stat{Start: 1, Comm: "test-a", Present: true}
		},
	}, func(stamp uint64) (uint32, uint64) { return pid, stamp },
		func(count *uint64, _ uint64) { *count += 1 },
		func(row Row[uint64]) Row[uint64] { return row },
	)
	tracker.Consume([]uint64{stamp - 1})
	drained := make(chan struct{})
	tracker.sources.Now = func() (uint64, error) {
		consume := func() {
			tracker.Consume([]uint64{stamp + 1})
			close(drained)
		}
		// If ingestion can run before the clock returns, force that order.
		// Otherwise let the event wait on the same lock as a ring drain.
		if tracker.mu.TryLock() {
			tracker.mu.Unlock()
			consume()
		} else {
			go consume()
		}
		return stamp, nil
	}
	require.NoError(t, tracker.Collect(t.Context()))
	<-drained
	assert.Equal(t, []Row[uint64]{{PID: pid, Start: 1, Comm: "test-a", CT: stamp}}, output.rows)

	tracker.sources.Now = func() (uint64, error) { return stamp + 10, nil }
	require.NoError(t, tracker.Collect(t.Context()))
	assert.Equal(t, []Row[uint64]{{PID: pid, Start: 1, Comm: "test-a", CT: stamp + 10, Current: 1}}, output.rows)
}

type testOutput struct {
	rows []Row[uint64]
}

func (o *testOutput) Publish(rows []Row[uint64]) error {
	o.rows = slices.Clone(rows)
	return nil
}
func (o *testOutput) Invalidate() {}
func (o *testOutput) Close()      {}
