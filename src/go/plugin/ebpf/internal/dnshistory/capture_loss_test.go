// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
)

func TestStoreCaptureLossAffectsPendingTerminalHorizon(t *testing.T) {
	for _, test := range []struct {
		name  string
		stats dns.Stats
	}{
		{name: "pending skips", stats: dns.Stats{PendingSkips: 1}},
		{name: "socket drops", stats: dns.Stats{SocketDrops: 1}},
		{name: "reassembly discards", stats: dns.Stats{ReassemblyDiscards: 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newClock()
			store := storeWithJournal(testDir(t), c, 8)
			startStore(t, store)
			run := store.Begin(defaultPolicy())
			start := c.afterWarmup()
			healthy := c.step(time.Second)
			run.checkpointAt(healthy, dns.Stats{})
			require.Equal(t, StateVerified, store.Coverage(t.Context(), start, healthy).State)

			dropped := c.step(time.Second)
			run.checkpointAt(dropped, test.stats)
			require.NotEqual(t, StateVerified, store.Coverage(t.Context(), healthy, dropped).State)

			end := c.step(10 * time.Second)
			run.checkpointAt(end, test.stats)
			deadline := dropped + dns.QueryTimeoutUsec
			require.NotEqual(t, StateVerified, store.Coverage(t.Context(), deadline, deadline+1).State)
			require.Equal(t, StateVerified, store.Coverage(t.Context(), deadline+1, end).State)
			require.Equal(t, StateUnknown, store.Coverage(t.Context(), start, healthy).State)
		})
	}
}

func TestStoreReplacementCannotVerifyOutgoingRun(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart-%t", restart), func(t *testing.T) {
			dir := testDir(t)
			c := newClock()
			store := storeWithJournal(dir, c, 8)
			stop := startStore(t, store)
			first := store.Begin(defaultPolicy())
			start := c.afterWarmup()
			first.Record(transaction(start, "first.example"))
			end := c.step(time.Second)
			first.checkpointAt(end, dns.Stats{})
			require.Equal(t, StateVerified, store.Coverage(t.Context(), start, end).State)
			first.End()
			if restart {
				stop()
				store = storeWithJournal(dir, c, 8)
				startStore(t, store)
			}
			next := store.Begin(defaultPolicy())
			nextStart := c.afterWarmup()
			nextEnd := c.step(time.Second)
			next.checkpointAt(nextEnd, dns.Stats{})
			current := store.Coverage(t.Context(), nextStart, nextEnd)
			require.Equal(t, StateVerified, current.State)
			require.NotNil(t, current.Retained)
			require.EqualValues(t, 1, current.Retained.Rows)
			require.Equal(t, StateUnknown, store.Coverage(t.Context(), start, end).State)
			require.Equal(t, StateUnknown, store.Coverage(t.Context(), nextStart-1, nextStart).State)
		})
	}
}
