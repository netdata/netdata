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

const inventoryTestArchive = "interior-archive.example"

type inventoryTestWriter struct {
	streamWriter
	archives *[]sdkjournal.RootRetentionFile
}

func (w inventoryTestWriter) Write(e dns.Event) error {
	if e.Domain == inventoryTestArchive {
		return nil // The fixture supplies these archive headers without creating their files.
	}
	return w.streamWriter.Write(e)
}

func (w inventoryTestWriter) RetentionInventory() (eventjournal.RetentionInventory, error) {
	inventory, err := w.streamWriter.RetentionInventory()
	if err != nil {
		return inventory, err
	}
	inventory.Files = append(inventory.Files, (*w.archives)...)
	for _, file := range *w.archives {
		inventory.Bytes += file.Bytes
	}
	return inventory, nil
}

func TestObservedAgeEvictionPreservesFreshCoverage(t *testing.T) {
	dir := testDir(t)
	policy := defaultPolicy()
	open := func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		writer, err := eventjournal.OpenWriter(ctx, eventjournal.WriterConfig[dns.Event]{
			Dir: dir, Source: Source, Policy: policy, Host: testHost{}, Encoder: encoder{},
			UniqueOwnerRealtime: true, QueueCapacity: 32,
		})
		if err != nil {
			return nil, err
		}
		return writer, writer.Start()
	}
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
	run.Checkpoint(through, dns.Stats{})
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
	fresh := c.step(time.Second)
	run.Record(transaction(fresh, "fresh.example"))
	end := c.step(time.Second)
	run.Checkpoint(end, dns.Stats{})
	result := second.Coverage(t.Context(), fresh, end)
	require.NotNil(t, result.Retained)
	require.EqualValues(t, 2, result.Retained.Rows)
	require.Equal(t, StateVerified, result.State, "%+v", result.Intervals)
}

func TestStoreObservedBoundsWhenInventoryFitsFileMarksAgain(t *testing.T) {
	for _, tc := range []struct {
		name           string
		uncheckpointed bool
		legacy         bool
	}{
		{name: "checkpointed"},
		{name: "uncheckpointed after unmarked eviction", uncheckpointed: true},
		{name: "legacy crash", uncheckpointed: true, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testDir(t)
			c := newClock()
			var archives []sdkjournal.RootRetentionFile
			openWorker := func(create bool) (*worker, func()) {
				store := storeWithJournal(dir, c, 8)
				open := store.open
				store.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
					writer, err := open(ctx, policy)
					if err != nil {
						return nil, err
					}
					return inventoryTestWriter{streamWriter: writer, archives: &archives}, nil
				}
				w := &worker{store: store, start: c.now().UnixMicro()}
				w.policy = defaultPolicy()
				w.policy.RotationDuration = time.Second
				w.ensureWriter(create)
				require.NotNil(t, w.writer)
				stop := func() {
					w.closeWriter()
					if w.lease != nil {
						require.NoError(t, w.lease.Unlock(ownerLockName))
						w.lease = nil
					}
				}
				t.Cleanup(stop)
				return w, stop
			}

			w, stop := openWorker(true)
			sequence := uint64(1)
			archive := func(rows uint64) {
				at := c.step(time.Second)
				archives = append(archives, sdkjournal.RootRetentionFile{
					Path:     filepath.Join(dir, fmt.Sprintf("interior-%016x.journal", sequence)),
					SeqnumID: sdkjournal.UUID{255}, Entries: rows, Bytes: 4096,
					HeadSeqnum: sequence, TailSeqnum: sequence + rows - 1,
					HeadRealtime: uint64(at), TailRealtime: uint64(at) + rows - 1,
				})
				sequence += rows
				for range rows {
					w.write(transaction(at, inventoryTestArchive))
				}
			}
			first := c.step(time.Second)
			w.write(transaction(first, "evicted.example"))
			archive(1)
			firstSurviving := c.step(time.Second)
			w.write(transaction(firstSurviving, "surviving.example"))
			for range maxFileMarks - 4 {
				archive(1)
			}
			archive(3) // The final header exceeds the mark cap but contributes to the row total.
			last := c.step(time.Second)
			w.write(transaction(last, "last.example"))
			w.checkpoint(checkpoint{at: c.step(time.Microsecond)})
			previous, err := readLedger(dir)
			require.NoError(t, err)
			require.True(t, previous.InventoryIncomplete)
			require.Len(t, previous.Files, maxFileMarks)
			require.Equal(t, uint64(maxFileMarks+3), w.retained.Rows)
			var markedRows uint64
			for _, mark := range previous.Files {
				markedRows += mark.Rows
			}
			require.Equal(t, uint64(maxFileMarks), markedRows)

			expiredBefore := int64(archives[0].TailRealtime) + 1
			archives = archives[1:]
			rows := uint64(maxFileMarks + 1)
			if tc.uncheckpointed {
				if tc.legacy {
					previous.Version = 1
					previous.Inventory = nil
					require.NoError(t, previous.save(dir))
					w.write(transaction(c.step(time.Microsecond), "uncheckpointed.example"))
					rows++
				} else {
					// The unknown append rotates into a new file. An eviction from
					// beyond the mark limit more than offsets its additional row.
					w.write(transaction(c.step(time.Second), "uncheckpointed.example"))
					archives = archives[:len(archives)-1]
					rows -= 2
				}
			}
			stop() // Flush journal writes without producing another worker checkpoint.

			oldest := w.head
			require.False(t, oldest.Active)
			require.Equal(t, first, int64(oldest.HeadRealtime))
			require.NoError(t, os.Remove(oldest.Path))
			c.step(time.Second)

			recovered, _ := openWorker(false)
			query := coverageQuery{after: first, before: c.now().UnixMicro()}
			for range 2 {
				current := recovered.coverage(query)
				require.NotNil(t, current.Retained)
				assert.False(t, recovered.state.InventoryIncomplete)
				assert.Equal(t, rows, current.Retained.Rows)
				if tc.uncheckpointed {
					assert.Zero(t, current.Retained.FirstObservedUsec)
					assert.Zero(t, current.Retained.LastObservedUsec)
				} else {
					assert.Equal(t, expiredBefore, recovered.state.ExpiredBefore)
					assert.Equal(t, firstSurviving, current.Retained.FirstObservedUsec)
					assert.Equal(t, last, current.Retained.LastObservedUsec)
				}
			}
		})
	}
}
