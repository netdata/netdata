// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
)

func TestObservedAgeEvictionPreservesFreshCoverage(t *testing.T) {
	dir := testDir(t)
	policy := defaultPolicy()
	open := openTestJournal(dir)
	c := newClock()
	current := c.now()
	seed, err := open(t.Context(), policy)
	require.NoError(t, err)
	require.NoError(t, seed.Write(transaction(current.Add(23*time.Hour).UnixMicro(), "future.example")))
	require.NoError(t, seed.Close())

	c.step(-25 * time.Hour)
	first := newStore(dir, c.now, 8)
	first.open = open
	stop := startStore(t, first)
	initial := first.Coverage(t.Context(), 0, 0)
	require.NotNil(t, initial.Retained)
	require.EqualValues(t, 1, initial.Retained.Rows)
	run := first.Begin(policy)
	corrected := c.step(time.Second)
	run.Record(transaction(corrected, "corrected.example"))
	through := c.step(time.Second)
	run.checkpointAt(through, dns.Stats{})
	require.EqualValues(t, 2, first.Coverage(t.Context(), corrected, through).Retained.Rows)
	stop() // Closing the actual writer removes the file containing the old corrected row.

	c.usec.Store(current.UnixMicro())
	second := newStore(dir, c.now, 8)
	second.open = open
	startStore(t, second)
	reopened := second.Coverage(t.Context(), 0, 0)
	require.NotNil(t, reopened.Retained)
	require.EqualValues(t, 1, reopened.Retained.Rows)
	run = second.Begin(policy)
	fresh := c.afterWarmup()
	run.Record(transaction(fresh, "fresh.example"))
	end := c.step(time.Second)
	run.checkpointAt(end, dns.Stats{})
	result := second.Coverage(t.Context(), fresh, end)
	require.NotNil(t, result.Retained)
	require.EqualValues(t, 2, result.Retained.Rows)
	require.Equal(t, StateVerified, result.State)
}
