// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func TestUnmarkedDeletionCannotCertifyOldCoverage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		legacy       bool
		removeMarked bool
		survivingMax bool
	}{
		{name: "wall rollback"},
		{name: "future survivor contributed saved maximum", removeMarked: true, survivingMax: true},
		{name: "legacy unordered inventory", legacy: true, removeMarked: true},
		{name: "legacy unordered inventory at cap with empty active file", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testDir(t)
			c := newClock()
			policy := defaultPolicy()
			policy.RotationDuration = time.Second
			start := c.now().UnixMicro()
			deletedAt := start + time.Second.Microseconds()
			survivingAt := deletedAt + time.Second.Microseconds()
			archiveCount, savedUpper := maxFileMarks-1, deletedAt
			if tc.survivingMax {
				archiveCount, savedUpper = maxFileMarks, survivingAt
			}
			archives := make([]sdkjournal.RootRetentionFile, archiveCount)
			observations := make(map[string]uint64, len(archives))
			for i := range archives {
				path := filepath.Join(dir, fmt.Sprintf("retained-%d.journal", i))
				stamp := uint64(survivingAt + int64(i) + 1)
				if (tc.legacy || tc.survivingMax) && i < 2 {
					stamp = uint64(start) + uint64(i) // An earlier physical file survives.
				}
				archives[i] = sdkjournal.RootRetentionFile{
					Path: path, SeqnumID: sdkjournal.UUID{255}, Entries: 1, Bytes: 4096,
					HeadSeqnum: uint64(i + 1), TailSeqnum: uint64(i + 1),
					HeadRealtime: stamp, TailRealtime: stamp,
				}
				observations[path] = stamp
			}
			newStoreWithArchives := func() *Store {
				s := storeWithJournal(dir, c, 8)
				open := s.open
				s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
					writer, err := open(ctx, policy)
					return inventoryTestWriter{streamWriter: writer, archives: &archives, observations: observations, archivesFirst: true}, err
				}
				return s
			}

			s := newStoreWithArchives()
			stop := startStore(t, s)
			run := s.Begin(policy)
			c.usec.Store(deletedAt)
			run.Record(transaction(deletedAt, "deleted.example"))
			c.usec.Store(survivingAt)
			run.Record(transaction(survivingAt, "survives.example"))
			proof := c.step(time.Second)
			run.checkpointAt(proof, dns.Stats{})
			initial := s.Coverage(t.Context(), 0, 0)
			require.NotNil(t, initial.Retained)
			require.EqualValues(t, len(archives)+2, initial.Retained.Rows)
			previous, err := readLedger(dir)
			require.NoError(t, err)
			require.True(t, previous.InventoryIncomplete)
			require.Equal(t, savedUpper, previous.Inventory.UnmarkedObservedMax)
			require.Equal(t, proof, s.VerifiedThrough())

			restart := tc.legacy || tc.survivingMax
			if restart {
				stop()
				if tc.removeMarked {
					archives = archives[1:]
				}
			}
			switch {
			case tc.legacy:
				previous, err = readLedger(dir)
				require.NoError(t, err)
				previous.Inventory.UnmarkedObservedMax = 0
				previous.UnverifiedOrdering = true
				require.NoError(t, previous.save(dir))
				c.step(time.Second)
			case tc.survivingMax:
				// The surviving max is now in the future. The lost row is
				// before the repeated-clock interval begins.
				c.usec.Store(deletedAt + 1)
			default:
				c.usec.Store(deletedAt - 10)
			}

			inventory, err := sdkjournal.InspectRootRetention(dir, Source)
			require.NoError(t, err)
			var deletedPath string
			for _, file := range inventory.Files {
				if !file.Active && int64(file.HeadRealtime) == deletedAt {
					deletedPath = file.Path
				}
			}
			require.NotEmpty(t, deletedPath)
			require.NoError(t, os.Remove(deletedPath))
			if restart {
				s = newStoreWithArchives()
				stop = startStore(t, s)
			}

			result := s.CoverageAt(t.Context(), deletedAt, deletedAt+1, proof)
			require.NotNil(t, result.Retained)
			require.EqualValues(t, len(archives)+1, result.Retained.Rows)
			if restart {
				assert.Equal(t, StateUnknown, result.State, "%+v", result.Intervals)
				assert.Equal(t, ReasonEvictionUnknown, result.Reason)
			} else {
				assert.Equal(t, StatePartial, result.State, "%+v", result.Intervals)
				assert.Equal(t, ReasonExpired, result.Reason)
			}
			c.usec.Store(proof + 2*time.Second.Microseconds())
			stop()
			archives = archives[1:]
			s = newStoreWithArchives()
			startStore(t, s)
			reopened := s.Coverage(t.Context(), deletedAt, deletedAt+1)
			assert.Equal(t, result.State, reopened.State)
			assert.Equal(t, result.Reason, reopened.Reason)
			run = s.Begin(policy)
			fresh := c.step(time.Second)
			run.Record(transaction(fresh, "fresh.example"))
			end := c.step(time.Second)
			run.checkpointAt(end, dns.Stats{})
			assert.Equal(t, StateVerified, s.Coverage(t.Context(), fresh, end).State)
		})
	}
}

func TestStoreObservedBoundsUseRetainedRangesAfterRestart(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	policy := defaultPolicy()
	policy.RotationDuration = time.Second
	first := storeWithJournal(dir, c, 8)
	stop := startStore(t, first)
	run := first.Begin(policy)
	wall := c.now().UnixMicro()
	future := c.step(time.Hour)
	run.Record(transaction(future, "future.example"))
	// The clock corrects before the recorder's next checkpoint. Shutdown
	// persists the actual inventory but has no checkpoint for the future row.
	c.usec.Store(wall + time.Second.Microseconds())
	stop()
	previous, err := readLedger(dir)
	require.NoError(t, err)
	require.NotNil(t, previous.Inventory)
	require.EqualValues(t, 1, previous.Inventory.Rows)
	require.Less(t, latestEvidence(previous.Intervals), future)

	second := storeWithJournal(dir, c, 8)
	startStore(t, second)
	run = second.Begin(policy)
	fresh := c.step(time.Second)
	run.Record(transaction(fresh, "fresh.example"))
	end := c.step(time.Microsecond)
	run.checkpointAt(end, dns.Stats{})

	result := second.Coverage(t.Context(), fresh, end)
	require.Equal(t, StateVerified, result.State)
	require.NotNil(t, result.Retained)
	require.EqualValues(t, 2, result.Retained.Rows)
	require.Less(t, result.Retained.FirstJournalUsec, result.Retained.LastJournalUsec)
	assert.Equal(t, fresh, result.Retained.FirstObservedUsec)
	assert.Equal(t, future, result.Retained.LastObservedUsec)
}
