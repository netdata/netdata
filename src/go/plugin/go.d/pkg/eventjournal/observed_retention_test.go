// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/require"
)

func TestObservedRetentionAfterClockCorrection(t *testing.T) {
	for _, changeMachine := range []bool{false, true} {
		name := "live clock correction"
		if changeMachine {
			name = "recovered machine"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			now := time.Now().Truncate(time.Microsecond)
			policy := testPolicy
			policy.MaxDuration = 24 * time.Hour
			policy.RotationDuration = 15 * time.Minute
			host := newTestHost()
			open := func() *sdkSink {
				t.Helper()
				sink, err := openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, host, true)
				require.NoError(t, err)
				return sink
			}

			sink := open()
			writeObservedTestRow(t, sink, now.Add(48*time.Hour), "before clock correction")
			if changeMachine {
				require.NoError(t, sink.close())
				host = newTestHost()
				host.machineID[0] ^= 0x80
				sink = open()
			}
			t.Cleanup(func() {
				if sink.log != nil {
					require.NoError(t, sink.close())
				}
			})
			writeObservedTestRow(t, sink, now, "after clock correction")
			require.NoError(t, sink.sync())

			inventory, err := sink.inspectRetention()
			require.NoError(t, err)
			require.Len(t, inventory.Files, 2)
			var before, after uint64
			for _, file := range inventory.Files {
				require.EqualValues(t, 1, file.Entries)
				reader, err := sdkjournal.OpenFile(file.Path)
				require.NoError(t, err)
				require.NoError(t, reader.Next())
				row, err := reader.GetEntry()
				require.NoError(t, err)
				require.NoError(t, reader.Close())
				switch string(row.Fields["MESSAGE"]) {
				case "before clock correction":
					before = row.Realtime
					observed := now.Add(48 * time.Hour).UnixMicro()
					require.Equal(t, strconv.FormatInt(observed, 10), string(row.Fields[sourceRealtimeField]))
					require.Equal(t, ObservedRange{EarliestUsec: uint64(observed), LatestUsec: uint64(observed)}, inventory.Observed[file.Path])
				case "after clock correction":
					after = row.Realtime
					observed := now.UnixMicro()
					require.Equal(t, strconv.FormatInt(observed, 10), string(row.Fields[sourceRealtimeField]))
					require.Equal(t, ObservedRange{EarliestUsec: uint64(observed), LatestUsec: uint64(observed)}, inventory.Observed[file.Path])
				default:
					t.Fatalf("unexpected test row: %s", row.Fields["MESSAGE"])
				}
			}
			require.Equal(t, uint64(now.Add(48*time.Hour).UnixMicro()), before)
			require.Equal(t, before+1, after, "a corrected observation gets a unique cursor without a restart gap")
			cursorPath := filepath.Join(dir, cursorStateName)
			require.NoFileExists(t, cursorPath, "appends and ordinary restarts do not checkpoint the cursor")

			require.NoError(t, sink.maintainObservedAge(now.Add(23*time.Hour)))
			inventory, err = sink.inspectRetention()
			require.NoError(t, err)
			require.Len(t, inventory.Files, 2, "age maintenance preserves observations within policy")

			require.NoError(t, sink.maintainObservedAge(now.Add(25*time.Hour)))
			inventory, err = sink.inspectRetention()
			require.NoError(t, err)
			require.Len(t, inventory.Files, 1)
			require.Equal(t, before, inventory.Files[0].TailRealtime, "only the genuinely future observation remains")
			require.Empty(t, sink.observedAge.pendingSync, "the deletion's directory sync completed")
			checkpoint, err := os.ReadFile(cursorPath)
			require.NoError(t, err)
			require.Equal(t, strconv.FormatUint(after, 10)+"\n", string(checkpoint), "eviction checkpoints the exact cursor before close")

			require.NoError(t, sink.close())
			sink = open()
			writeObservedTestRow(t, sink, now.Add(25*time.Hour), "after restart")
			inventory, err = sink.inspectRetention()
			require.NoError(t, err)
			require.Len(t, inventory.Files, 2)
			var newHead uint64
			for _, file := range inventory.Files {
				if file.Active {
					newHead = file.HeadRealtime
				}
			}
			require.Greater(t, newHead, after, "restart preserves the expired row's cursor floor")
		})
	}
}

func TestObservedRetentionWithMixedLegacyArchive(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	host := newTestHost()
	legacy, err := sdkjournal.NewLog(dir, sdkjournal.LogConfig{
		Source: testSource, StrictSystemdNaming: true, RootRetention: true,
		Options: sdkjournal.Options{MachineID: host.MachineID(), BootID: host.BootID()},
	})
	require.NoError(t, err)
	for i, observed := range []time.Time{now.Add(time.Hour), now.Add(-48 * time.Hour)} {
		require.NoError(t, legacy.AppendMapWithOptions(
			map[string]string{"MESSAGE": "legacy test row", sourceRealtimeField: strconv.FormatInt(observed.UnixMicro(), 10)},
			sdkjournal.EntryOptions{
				RealtimeUsec:  uint64(now.Add(72*time.Hour).UnixMicro()) + uint64(i),
				MonotonicUsec: uint64(i + 1), MonotonicUsecSet: true,
			},
		))
	}
	require.NoError(t, legacy.Close())

	policy := testPolicy
	policy.MaxDuration = 24 * time.Hour
	sink, err := openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, host, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sink.close()) })
	inventory, err := sink.inspectRetention()
	require.NoError(t, err)
	var legacyPath string
	for _, file := range inventory.Files {
		if file.Entries > 0 {
			require.EqualValues(t, 2, file.Entries)
			legacyPath = file.Path
		}
	}
	require.FileExists(t, legacyPath, "the older final observation cannot expire the younger row")
	require.Equal(t, ObservedRange{
		EarliestUsec: uint64(now.Add(-48 * time.Hour).UnixMicro()),
		LatestUsec:   uint64(now.Add(time.Hour).UnixMicro()),
	}, inventory.Observed[legacyPath])
	foreignMachine := host.MachineID()
	foreignMachine[0] ^= 0x80
	obstruction := filepath.Join(dir, foreignMachine.String())
	require.NoError(t, os.WriteFile(obstruction, nil, 0o640))
	require.ErrorContains(t, sink.maintainObservedAge(now.Add(26*time.Hour)), "unexpected root entry")
	require.FileExists(t, legacyPath, "invalid owner inventory prevents deletion")
	require.NoError(t, os.Remove(obstruction))

	require.NoError(t, sink.maintainObservedAge(now.Add(26*time.Hour)))
	require.NoFileExists(t, legacyPath)
}

func TestObservedRetentionPreservesSDKSizeLimit(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	host := newTestHost()
	policy := testPolicy
	policy.MaxDuration = 24 * time.Hour
	sink, err := openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, host, true)
	require.NoError(t, err)
	writeObservedTestRow(t, sink, now, "first machine")
	require.NoError(t, sink.close())

	files, err := filepath.Glob(filepath.Join(dir, host.MachineID().String(), "*.journal"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	info, err := os.Stat(files[0])
	require.NoError(t, err)

	policy.MaxSize = uint64(info.Size())
	host = newTestHost()
	host.machineID[0] ^= 0x80
	sink, err = openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, host, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sink.close()) })
	writeObservedTestRow(t, sink, now, "second machine")
	require.NoFileExists(t, files[0], "the SDK evicts by size even within the age limit")
}

func TestOwnerCursorSurvivesLegacySizeEvictionOnOpen(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	host := newTestHost()
	policy := testPolicy
	legacy, err := openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, host, false)
	require.NoError(t, err)
	future := now.Add(48 * time.Hour)
	writeObservedTestRow(t, legacy, future, "legacy row")
	require.NoError(t, legacy.close())
	require.NoFileExists(t, filepath.Join(dir, cursorStateName))

	policy.MaxSize = 1 // Only the protected active file may exceed the size budget.
	sink, err := openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, host, true)
	require.NoError(t, err)
	inventory, err := sink.inspectRetention()
	require.NoError(t, err)
	require.Len(t, inventory.Files, 1)
	require.Zero(t, inventory.Files[0].Entries, "the legacy archive was evicted")
	require.NoError(t, sink.close())

	sink, err = openSDKSink(t.Context(), dir, testSource, testPolicy, OwnerRetention, host, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sink.close()) })
	writeObservedTestRow(t, sink, now, "new row after losing the legacy cursor file")
	inventory, err = sink.inspectRetention()
	require.NoError(t, err)
	require.Len(t, inventory.Files, 1)
	require.Equal(t, uint64(future.UnixMicro())+1, inventory.Files[0].HeadRealtime)
}

func TestOwnerCursorSurvivesSizeEvictionOnClose(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	future := now.Add(48 * time.Hour)
	host := newTestHost()
	policy := testPolicy
	policy.MaxSize = 1
	sink, err := openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, host, true)
	require.NoError(t, err)
	writeObservedTestRow(t, sink, future, "protected active row")
	require.NoFileExists(t, filepath.Join(dir, cursorStateName))
	require.NoError(t, sink.close())

	inventory, err := sdkjournal.InspectRootRetention(dir, testSource)
	require.NoError(t, err)
	require.Empty(t, inventory.Files, "closing released size protection for the active row")
	sink, err = openSDKSink(t.Context(), dir, testSource, testPolicy, OwnerRetention, host, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sink.close()) })
	writeObservedTestRow(t, sink, now, "new row after losing the active cursor file")
	current, err := sink.inspectRetention()
	require.NoError(t, err)
	require.Len(t, current.Files, 1)
	require.Equal(t, uint64(future.UnixMicro())+1, current.Files[0].HeadRealtime)
}

func TestObservedRetentionLeavesExpiredFileWhenCursorCheckpointFails(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	policy := testPolicy
	policy.MaxDuration = 24 * time.Hour
	sink, err := openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, newTestHost(), true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sink.close()) })
	writeObservedTestRow(t, sink, now, "to be expired")

	cursorPath := filepath.Join(dir, cursorStateName)
	require.NoError(t, os.Mkdir(cursorPath, 0o700))
	require.ErrorContains(t, sink.maintainObservedAge(now.Add(25*time.Hour)), "write journal cursor checkpoint")
	inventory, err := sink.inspectRetention()
	require.NoError(t, err)
	require.Len(t, inventory.Files, 1)
	require.EqualValues(t, 1, inventory.Files[0].Entries)

	require.NoError(t, os.Remove(cursorPath))
	require.NoError(t, sink.maintainObservedAge(now.Add(25*time.Hour)))
	inventory, err = sink.inspectRetention()
	require.NoError(t, err)
	require.Empty(t, inventory.Files)
}

func writeObservedTestRow(t *testing.T, sink *sdkSink, observed time.Time, message string) {
	t.Helper()
	fields := Fields{}
	fields.AddString("MESSAGE", message)
	fields.AddInt(sourceRealtimeField, observed.UnixMicro())
	require.NoError(t, sink.writeRaw(fields.Payloads(), fields.BinaryFields(), observed.UnixMicro(), 1000))
}
