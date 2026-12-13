// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type inventoryTestEncoder struct{ testEncoder }

func (e inventoryTestEncoder) Encode(row *testEvent, fields *Fields) error {
	if err := e.testEncoder.Encode(row, fields); err != nil {
		return err
	}
	fields.AddInt(sourceRealtimeField, row.realtime)
	return nil
}

func TestRetentionInventoryIncludesRowsWrittenAndEvictedBeforeFlush(t *testing.T) {
	for _, testcase := range []struct {
		name    string
		maxSize uint64
	}{
		{name: "rotation preserves all rows"},
		{name: "byte retention evicts two archives", maxSize: 1},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			policy := testPolicy
			policy.MaxDuration = 24 * time.Hour
			policy.MaxSize = testcase.maxSize
			policy.RotationDuration = time.Minute
			writer, err := OpenWriter(t.Context(), WriterConfig[*testEvent]{
				Dir:                 t.TempDir(),
				Source:              testSource,
				Policy:              policy,
				UniqueOwnerRealtime: true,
				Host:                newTestHost(),
				Encoder:             inventoryTestEncoder{},
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, writer.Close()) })
			require.NoError(t, writer.Start())
			initial, err := writer.RetentionInventory()
			require.NoError(t, err)
			require.Equal(t, Retained{Bytes: initial.Bytes}, initial.Summary())

			now := time.Now()
			future := now.Add(4 * time.Hour).UnixMicro()
			recent := now.Add(2 * time.Minute).UnixMicro()
			for range 2 {
				require.NoError(t, writer.Write(&testEvent{message: "first active file", realtime: future}))
			}
			prior, err := writer.RetentionInventory()
			require.NoError(t, err)
			require.EqualValues(t, 2, prior.Summary().Rows)

			for _, observed := range []int64{now.UnixMicro(), recent} {
				require.NoError(t, writer.Write(&testEvent{message: "record", realtime: observed}))
			}
			inventory, err := writer.RetentionInventory()
			require.NoError(t, err)
			want := Retained{Rows: 4, Bytes: inventory.Bytes, FirstJournalUsec: future, LastJournalUsec: future + 3,
				FirstObservedUsec: now.UnixMicro(), LastObservedUsec: future}
			if testcase.maxSize > 0 {
				want.Rows = 1
				want.FirstJournalUsec = future + 3
				want.FirstObservedUsec, want.LastObservedUsec = recent, recent
				require.EqualValues(t, 3, inventory.EvictedRows)
				require.Zero(t, inventory.EvictedThroughUsec, "the archives were evicted before their source ranges were read")
			} else {
				require.Zero(t, inventory.EvictedRows)
				require.Zero(t, inventory.EvictedThroughUsec)
			}
			require.Equal(t, want, inventory.Summary())
			require.False(t, inventory.ContinuityLost)

			next, err := writer.RetentionInventory()
			require.NoError(t, err)
			require.Equal(t, want, next.Summary())
			require.Zero(t, next.EvictedRows)
			require.Zero(t, next.EvictedThroughUsec)
			require.False(t, next.ContinuityLost)
		})
	}
}

func TestRetentionInventoryKeepsObservedAgeEvictionsUntilSuccessfulSnapshot(t *testing.T) {
	dir := t.TempDir()
	host := newTestHost()
	policy := testPolicy
	policy.MaxDuration = 24 * time.Hour
	policy.RotationDuration = time.Minute
	sink, err := openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, host, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sink.close()) })

	now := time.Now()
	future := now.Add(48 * time.Hour)
	lastExpired := now.Add(30 * time.Second)
	writeObservedTestRow(t, sink, future, "future row")
	writeObservedTestRow(t, sink, now, "age-expired row")
	writeObservedTestRow(t, sink, lastExpired, "age-expired row")
	require.NoError(t, sink.maintainObservedAge(now.Add(25*time.Hour)))

	otherHost := newTestHost()
	otherHost.machineID[0] ^= 0x80
	invalid := filepath.Join(dir, otherHost.MachineID().String())
	require.NoError(t, os.WriteFile(invalid, nil, 0o600))
	_, err = sink.inspectRetention()
	require.ErrorContains(t, err, "unexpected root entry")
	require.NoError(t, os.Remove(invalid))

	inventory, err := sink.inspectRetention()
	require.NoError(t, err)
	require.EqualValues(t, 2, inventory.EvictedRows)
	require.EqualValues(t, lastExpired.UnixMicro(), inventory.EvictedThroughUsec)
	require.Equal(t, Retained{Rows: 1, Bytes: inventory.Bytes, FirstJournalUsec: future.UnixMicro(), LastJournalUsec: future.UnixMicro(),
		FirstObservedUsec: future.UnixMicro(), LastObservedUsec: future.UnixMicro()}, inventory.Summary())

	next, err := sink.inspectRetention()
	require.NoError(t, err)
	require.Zero(t, next.EvictedRows)
	require.Zero(t, next.EvictedThroughUsec)
}
