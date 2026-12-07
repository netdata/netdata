// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStoreOffCoverageEndsAtCurrentTime(t *testing.T) {
	for _, previouslyRecording := range []bool{false, true} {
		name := "never started"
		if previouslyRecording {
			name = "after recording stopped"
		}
		t.Run(name, func(t *testing.T) {
			clock := newClock()
			store := storeWithJournal(testDir(t), clock, 4)
			startStore(t, store)
			// Start the worker before advancing the store clock.
			store.Coverage(t.Context(), 0, 0)
			if previouslyRecording {
				run := store.Begin(defaultPolicy())
				clock.step(time.Second)
				run.End()
			}
			now := clock.step(time.Second)
			for _, test := range []struct {
				name          string
				after, before int64
				state         string
				intervals     []Interval
			}{
				{"past", now - 10, now, StateDisabled, []Interval{
					{AfterUsec: now - 10, BeforeUsec: now, State: StateDisabled, Reason: ReasonDisabled},
				}},
				{"straddles now", now - 10, now + 10, StatePartial, []Interval{
					{AfterUsec: now - 10, BeforeUsec: now, State: StateDisabled, Reason: ReasonDisabled},
					{AfterUsec: now, BeforeUsec: now + 10, State: StateUnknown, Reason: ReasonNoCheckpoint},
				}},
				{"starts now", now, now + 10, StateUnknown, []Interval{
					{AfterUsec: now, BeforeUsec: now + 10, State: StateUnknown, Reason: ReasonNoCheckpoint},
				}},
				{"future", now + 10, now + 20, StateUnknown, []Interval{
					{AfterUsec: now + 10, BeforeUsec: now + 20, State: StateUnknown, Reason: ReasonNoCheckpoint},
				}},
			} {
				t.Run(test.name, func(t *testing.T) {
					result := store.Coverage(t.Context(), test.after, test.before)
					require.Equal(t, test.state, result.State)
					require.Equal(t, test.intervals, result.Intervals)
				})
			}
		})
	}
}
