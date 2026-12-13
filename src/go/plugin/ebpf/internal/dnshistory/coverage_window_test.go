// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
)

func TestStoreOffCoverageEndsAtCurrentTime(t *testing.T) {
	for _, previouslyRecording := range []bool{false, true} {
		name := "never started"
		if previouslyRecording {
			name = "after recording stopped"
		}
		t.Run(name, func(t *testing.T) {
			c := newClock()
			store := storeWithJournal(testDir(t), c, 4)
			startStore(t, store)
			require.True(t, store.Coverage(t.Context(), 0, 0).StreamAbsent)
			if previouslyRecording {
				run := store.Begin(defaultPolicy())
				c.step(time.Second)
				run.End()
			}
			now := c.step(time.Second)
			for _, test := range []struct {
				name          string
				after, before int64
				state         string
			}{
				{"past", now - 10, now, StateDisabled},
				{"straddles now", now - 10, now + 10, StateUnknown},
				{"starts now", now, now + 10, StateUnknown},
				{"future", now + 10, now + 20, StateUnknown},
			} {
				t.Run(test.name, func(t *testing.T) {
					result := store.Coverage(t.Context(), test.after, test.before)
					require.Equal(t, test.state, result.State)
					require.False(t, result.Recording)
				})
			}
		})
	}
}

func TestStoreClockRepeatCannotVerifyRepeatedWallTime(t *testing.T) {
	c := newClock()
	store := storeWithJournal(testDir(t), c, 8)
	startStore(t, store)
	run := store.Begin(defaultPolicy())
	start := c.afterWarmup()
	high := c.step(20 * time.Second)
	run.checkpointAt(high, dns.Stats{})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), start, high).State)
	proof := store.Proof()

	repeated := c.step(-10 * time.Second)
	run.Record(transaction(repeated, "repeated.example"))
	run.checkpointAt(c.step(time.Second), dns.Stats{})
	current := store.CoverageAt(t.Context(), repeated, repeated+1, proof)
	require.Equal(t, StateUnknown, current.State)
	require.NotNil(t, current.Retained)
	require.EqualValues(t, 1, current.Retained.Rows)

	resumedAt := c.step(25 * time.Second)
	end := c.step(time.Second)
	run.checkpointAt(end, dns.Stats{})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), resumedAt, end).State)
	require.Equal(t, StateUnknown, store.Coverage(t.Context(), repeated, repeated+1).State)
	require.Equal(t, StateUnknown, store.Coverage(t.Context(), high-1, high).State)
}

func TestStoreCoverageExcludesPendingWallDeadline(t *testing.T) {
	c := newClock()
	store := storeWithJournal(testDir(t), c, 8)
	startStore(t, store)
	var sink dns.HistorySink
	run, err := store.BeginCapture(t.Context(), defaultPolicy(), func(attached dns.HistorySink) {
		sink = attached
	})
	require.NoError(t, err)
	require.NotNil(t, sink)
	start := c.afterWarmup()
	deadline := c.step(time.Duration(dns.QueryTimeoutUsec) * time.Microsecond)
	wall := c.step(time.Minute)
	sink.Checkpoint(dns.HistoryCheckpoint{AtUsec: wall, VerifiedThroughUsec: deadline})
	require.Equal(t, StateVerified, store.Coverage(t.Context(), start, deadline).State)
	require.Equal(t, StateUnknown, store.Coverage(t.Context(), deadline, deadline+1).State)

	event := transaction(deadline, "late-timeout.example")
	event.StartUsec = start
	event.TimedOut = true
	run.Record(event)
	next := c.step(time.Second)
	sink.Checkpoint(dns.HistoryCheckpoint{AtUsec: next, VerifiedThroughUsec: next})
	result := store.Coverage(t.Context(), deadline, next)
	require.Equal(t, StateVerified, result.State)
	require.NotNil(t, result.Retained)
	require.EqualValues(t, 1, result.Retained.Rows)
}
