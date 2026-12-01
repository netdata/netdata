// SPDX-License-Identifier: GPL-3.0-or-later

package pidtracker

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidring"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrackerKeepsEventsAfterBaselineCutoffAcrossClockDomains(t *testing.T) {
	const pid, cutoff, publication = 17, 10, 10_000
	output := &testOutput{}
	tracker := newTestTracker(output)
	tracker.Consume([]pidring.Event{{TGID: pid, Time: cutoff - 1}})
	drained := make(chan struct{})
	tracker.sources.PublicationTime = func() (uint64, error) { return publication, nil }
	tracker.sources.EventTime = func() (uint64, error) {
		consume := func() {
			tracker.Consume([]pidring.Event{{TGID: pid, Time: cutoff + 1}})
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
		return cutoff, nil
	}
	require.NoError(t, tracker.Collect(t.Context()))
	<-drained
	assert.Equal(t, []Row[uint64]{{PID: pid, Start: pid, CT: publication}}, output.rows)

	tracker.Consume([]pidring.Event{{TGID: pid, Time: cutoff}})
	tracker.sources.PublicationTime = func() (uint64, error) { return publication + 10, nil }
	tracker.sources.EventTime = func() (uint64, error) {
		t.Fatal("an existing process must keep its cutoff")
		return 0, nil
	}
	require.NoError(t, tracker.Collect(t.Context()))
	assert.Equal(t, []Row[uint64]{{PID: pid, Start: pid, CT: publication + 10, Current: 1}}, output.rows)
}

func TestTrackerInvalidatesOnClockFailure(t *testing.T) {
	for _, failingClock := range []string{"publication", "event"} {
		t.Run(failingClock, func(t *testing.T) {
			output := &testOutput{}
			tracker := newTestTracker(output)
			tracker.Consume([]pidring.Event{{TGID: 17, Time: 9}})
			tracker.sources.PublicationTime = func() (uint64, error) { return 100, nil }
			tracker.sources.EventTime = func() (uint64, error) { return 10, nil }
			require.NoError(t, tracker.Collect(t.Context()))
			require.Len(t, output.rows, 1)

			clockErr := errors.New("clock unavailable")
			fail := func() (uint64, error) { return 0, clockErr }
			tracker.sources.PublicationTime = func() (uint64, error) { return 120, nil }
			tracker.sources.EventTime = func() (uint64, error) { return 20, nil }
			if failingClock == "publication" {
				tracker.sources.PublicationTime = fail
			} else {
				tracker.sources.EventTime = fail
			}
			tracker.Consume([]pidring.Event{{TGID: 17, Time: 11}, {TGID: 23, Time: 11}})
			require.ErrorIs(t, tracker.Collect(t.Context()), clockErr)
			assert.False(t, output.scanning)
			assert.Equal(t, 1, output.invalidations)
			assert.Empty(t, output.rows)
			assert.False(t, tracker.processes[23].known)

			tracker.Consume([]pidring.Event{{TGID: 17, Time: 21}, {TGID: 23, Time: 21}})
			tracker.sources.PublicationTime = func() (uint64, error) { return 130, nil }
			tracker.sources.EventTime = func() (uint64, error) { return 30, nil }
			require.NoError(t, tracker.Collect(t.Context()))
			assert.Equal(t, []Row[uint64]{
				{PID: 17, Start: 17, CT: 130, Current: 2},
				{PID: 23, Start: 23, CT: 130},
			}, output.rows)
		})
	}
}

func TestTrackerFinishesScanAfterCancellationAndPublishFailure(t *testing.T) {
	output := &testOutput{}
	tracker := newTestTracker(output)
	tracker.Consume([]pidring.Event{{TGID: 17, Time: 9}})
	tracker.sources.PublicationTime = func() (uint64, error) { return 100, nil }
	tracker.sources.EventTime = func() (uint64, error) { return 10, nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	task := tracker.sources.Task
	tracker.sources.Task = func(pid uint32) taskidentity.Stat {
		require.True(t, output.scanning)
		cancel()
		return task(pid)
	}
	require.ErrorIs(t, tracker.Collect(ctx), context.Canceled)
	require.False(t, output.scanning)
	require.Empty(t, output.rows)

	tracker.sources.Task = task
	output.publishErr = errors.New("publication busy")
	require.ErrorIs(t, tracker.Collect(t.Context()), output.publishErr)
	require.False(t, output.scanning)
	output.publishErr = nil
	require.NoError(t, tracker.Collect(t.Context()))
	require.False(t, output.scanning)
	require.Len(t, output.rows, 1)
}

func newTestTracker(output *testOutput) *Tracker[uint64, Row[uint64]] {
	return New(output, Sources{
		Task: func(pid uint32) taskidentity.Stat { return taskidentity.Stat{Start: uint64(pid), Present: true} },
	}, 0,
		func(count *uint64, _ pidring.Event) { *count += 1 },
		func(row Row[uint64]) Row[uint64] { return row },
	)
}

type testOutput struct {
	rows          []Row[uint64]
	invalidations int
	scanning      bool
	publishErr    error
}

func (o *testOutput) BeginScan() func() {
	o.scanning = true
	return func() { o.scanning = false }
}

func (o *testOutput) Publish(rows []Row[uint64]) error {
	if o.publishErr != nil {
		return o.publishErr
	}
	o.rows = slices.Clone(rows)
	return nil
}

func (o *testOutput) Invalidate() {
	o.invalidations++
	o.rows = nil
}

func (o *testOutput) Close() {}
