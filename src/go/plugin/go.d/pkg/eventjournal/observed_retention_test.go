// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
			checkpoint, err := os.ReadFile(cursorPath)
			require.NoError(t, err)
			require.Equal(t, strconv.FormatUint(after, 10)+"\n", string(checkpoint), "sync checkpoints the confirmed cursor")

			require.NoError(t, sink.maintainObservedAge(now.Add(23*time.Hour)))
			inventory, err = sink.inspectRetention()
			require.NoError(t, err)
			require.Len(t, inventory.Files, 2, "age maintenance preserves observations within policy")

			require.NoError(t, sink.maintainObservedAge(now.Add(25*time.Hour)))
			inventory, err = sink.inspectRetention()
			require.NoError(t, err)
			require.Len(t, inventory.Files, 1)
			require.Equal(t, before, inventory.Files[0].TailRealtime, "only the genuinely future observation remains")
			require.EqualValues(t, 1, inventory.EvictedRows)
			require.False(t, inventory.ContinuityLost)
			require.Empty(t, sink.observedAge.pendingSync, "the deletion's directory sync completed")
			checkpoint, err = os.ReadFile(cursorPath)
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
	inventory, err := sink.inspectRetention()
	require.NoError(t, err)
	require.EqualValues(t, 1, inventory.EvictedRows)
	require.EqualValues(t, now.UnixMicro(), inventory.EvictedThroughUsec)
}

func TestObservedRetentionPrunesUnreadableArchiveOnlyBySize(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	future := now.Add(time.Hour)
	host := newTestHost()
	oldHost := newTestHost()
	oldHost.machineID[0] ^= 0x80
	old, err := openSDKSink(t.Context(), dir, testSource, testPolicy, OwnerRetention, oldHost, true)
	require.NoError(t, err)
	writeObservedTestRow(t, old, now.Add(-48*time.Hour), "expired by saved realtime")
	require.NoError(t, old.close())

	seed, err := openSDKSink(t.Context(), dir, testSource, testPolicy, OwnerRetention, host, true)
	require.NoError(t, err)
	writeObservedTestRow(t, seed, future, "archived row")
	require.NoError(t, seed.close())

	inventory, err := sdkjournal.InspectRootRetention(dir, testSource)
	require.NoError(t, err)
	require.Len(t, inventory.Files, 2)
	young, expired := inventory.Files[0], inventory.Files[1]
	require.Equal(t, host.MachineID(), young.MachineID)
	require.Equal(t, oldHost.MachineID(), expired.MachineID)
	require.False(t, young.Active)
	corruptObservedArchiveIndex(t, young.Path, future)

	host.machineID[0] ^= 0x40
	policy := testPolicy
	policy.MaxDuration = 24 * time.Hour
	policy.MaxSize = bytesPerGB
	require.Less(t, inventory.Bytes, policy.MaxSize)
	sink, err := openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, host, true)
	require.ErrorContains(t, err, "cyclic FIELD DATA chain")
	require.Nil(t, sink)
	require.FileExists(t, young.Path)
	require.NoFileExists(t, expired.Path, "the age sweep removes a provably expired archive even when open returns an error")

	policy.MaxSize = 1 // Only the protected active file may exceed the size budget.
	sink, err = openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, host, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sink.close()) })
	require.NoFileExists(t, young.Path)
	checkpoint, err := os.ReadFile(filepath.Join(dir, cursorStateName))
	require.NoError(t, err)
	require.Equal(t, strconv.FormatInt(future.UnixMicro(), 10)+"\n", string(checkpoint))

	writeObservedTestRow(t, sink, time.Now(), "new row after size eviction")
	current, err := sink.inspectRetention()
	require.NoError(t, err)
	require.Len(t, current.Files, 1)
	require.Equal(t, uint64(future.UnixMicro())+1, current.Files[0].HeadRealtime)
}

func TestObservedRetentionPrunesExpiredRowsBesideUnreadableArchive(t *testing.T) {
	for _, action := range []string{"sweep", "close"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			now := time.Now()
			future := now.Add(time.Hour)
			policy := testPolicy
			policy.MaxDuration = 24 * time.Hour
			policy.MaxSize = bytesPerGB
			sink, err := openSDKSink(t.Context(), dir, testSource, policy, OwnerRetention, newTestHost(), true)
			require.NoError(t, err)
			t.Cleanup(func() {
				if sink.log != nil {
					_ = sink.close()
				}
			})
			writeObservedTestRow(t, sink, future, "young row")
			writeObservedTestRow(t, sink, now.Add(-48*time.Hour), "expired by source realtime")

			before, err := sdkjournal.InspectRootRetention(dir, testSource)
			require.NoError(t, err)
			require.Len(t, before.Files, 2)
			require.Less(t, before.Bytes, policy.MaxSize)
			var archive string
			for _, file := range before.Files {
				if file.Active {
					require.Equal(t, uint64(future.UnixMicro())+1, file.TailRealtime)
				} else {
					archive = file.Path
				}
			}
			corruptObservedArchiveIndex(t, archive, future)

			if action == "sweep" {
				err = sink.sweepRetention()
			} else {
				err = sink.close()
			}
			require.ErrorContains(t, err, "cyclic FIELD DATA chain")

			after, err := sdkjournal.InspectRootRetention(dir, testSource)
			require.NoError(t, err)
			require.Len(t, after.Files, 1, "only the archive with unverified age remains")
			require.Equal(t, archive, after.Files[0].Path)
			checkpoint, err := os.ReadFile(filepath.Join(dir, cursorStateName))
			require.NoError(t, err)
			require.Equal(t, strconv.FormatInt(future.UnixMicro()+1, 10)+"\n", string(checkpoint))
		})
	}
}

func corruptObservedArchiveIndex(t *testing.T, archive string, observed time.Time) {
	t.Helper()
	// Link the compact DATA object's next_field_offset back to itself.
	// The journal header stays readable, but the indexed source time cannot
	// establish that the archive has expired.
	raw, err := os.ReadFile(archive)
	require.NoError(t, err)
	const compactDataHeaderSize, nextFieldOffset = 72, 32
	payload := sourceRealtimeField + "=" + strconv.FormatInt(observed.UnixMicro(), 10)
	objectOffset := bytes.Index(raw, []byte(payload)) - compactDataHeaderSize
	require.Positive(t, objectOffset)
	var link [8]byte
	binary.LittleEndian.PutUint64(link[:], uint64(objectOffset))
	fp, err := os.OpenFile(archive, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, writeErr := fp.WriteAt(link[:], int64(objectOffset+nextFieldOffset))
	require.NoError(t, fp.Close())
	require.NoError(t, writeErr)
	_, err = readObservedRange(archive)
	require.ErrorContains(t, err, "cyclic FIELD DATA chain")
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
	require.EqualValues(t, 1, inventory.EvictedRows)
	require.Zero(t, inventory.EvictedThroughUsec, "the unopened archive has no known source bound")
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

func TestOwnerCursorSurvivesRecoveredTailLoss(t *testing.T) {
	const childDir = "NETDATA_TEST_EVENTJOURNAL_CURSOR_CRASH_DIR"
	observed := time.Unix(1_900_000_000, 0)
	host := newTestHost()
	if dir := os.Getenv(childDir); dir != "" {
		sink, err := openSDKSink(t.Context(), dir, testSource, testPolicy, OwnerRetention, host, true)
		require.NoError(t, err)
		writeObservedTestRow(t, sink, observed, "unsynced row")
		require.NoFileExists(t, filepath.Join(dir, cursorStateName))
		os.Exit(0) // Leave the active file visible without syncing or closing it.
	}

	dir := t.TempDir()
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestOwnerCursorSurvivesRecoveredTailLoss$")
	cmd.Env = append(os.Environ(), childDir+"="+dir)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)

	before, err := sdkjournal.InspectRootRetention(dir, testSource)
	require.NoError(t, err)
	require.Len(t, before.Files, 1)
	require.True(t, before.Files[0].Active)

	recovered, err := openSDKSink(t.Context(), dir, testSource, testPolicy, OwnerRetention, host, true)
	require.NoError(t, err)
	t.Cleanup(func() {
		if recovered.log != nil {
			require.NoError(t, recovered.close())
		}
	})
	inventory, err := recovered.inspectRetention()
	require.NoError(t, err)
	var cursor uint64
	for _, file := range inventory.Files {
		if file.Entries > 0 {
			cursor = max(cursor, file.TailRealtime)
		}
	}
	require.Equal(t, uint64(observed.UnixMicro()), cursor, "the recovered row is visible before a writer flush")
	checkpoint, checkpointErr := os.ReadFile(filepath.Join(dir, cursorStateName))
	require.NoError(t, recovered.close())

	// Simulate recovering only the stream directory and its cursor checkpoint
	// after losing the journal backing the previously visible row.
	inventoryAfterClose, err := sdkjournal.InspectRootRetention(dir, testSource)
	require.NoError(t, err)
	require.Len(t, inventoryAfterClose.Files, 1)
	require.NoError(t, os.Remove(inventoryAfterClose.Files[0].Path))

	replacement, err := openSDKSink(t.Context(), dir, testSource, testPolicy, OwnerRetention, host, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, replacement.close()) })
	writeObservedTestRow(t, replacement, observed.Add(-time.Hour), "replacement after clock correction")
	inventory, err = replacement.inspectRetention()
	require.NoError(t, err)
	require.Len(t, inventory.Files, 1)
	require.Equal(t, cursor+1, inventory.Files[0].HeadRealtime, "an exclusive anchor at the recovered cursor must include the replacement")
	require.NoError(t, checkpointErr)
	require.Equal(t, strconv.FormatUint(cursor, 10)+"\n", string(checkpoint))
}

func TestOwnerCursorSyncRetriesNewJournalDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("renaming a directory with an open journal requires Unix semantics")
	}
	for _, unique := range []bool{false, true} {
		name := "ordinary owner"
		if unique {
			name = "unique cursor"
		}
		t.Run(name, func(t *testing.T) {
			policy := testPolicy
			policy.RotationDuration = time.Minute
			sink, err := openSDKSink(t.Context(), t.TempDir(), testSource, policy, OwnerRetention, newTestHost(), unique)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sink.close()) })

			syncWithoutDirectory := func() error {
				t.Helper()
				dir := sink.log.JournalDirectory()
				moved := dir + "-moved"
				require.NoError(t, os.Rename(dir, moved))
				defer func() { require.NoError(t, os.Rename(moved, dir)) }()
				return sink.sync()
			}

			now := time.Now()
			writeObservedTestRow(t, sink, now, "first active row")
			if !unique {
				require.NoError(t, syncWithoutDirectory())
				return
			}

			writeObservedTestRow(t, sink, now.Add(2*time.Minute), "rotate before the first sync")
			require.ErrorContains(t, syncWithoutDirectory(), "sync journal directory")
			require.ErrorContains(t, syncWithoutDirectory(), "sync journal directory", "a failed directory barrier is retried")
			require.NoError(t, sink.sync())
			require.NoError(t, syncWithoutDirectory(), "subsequent flushes only sync the file")

			writeObservedTestRow(t, sink, now.Add(4*time.Minute), "row in a rotated active file")
			require.ErrorContains(t, syncWithoutDirectory(), "sync journal directory", "rotation creates a new active filename")
			require.NoError(t, sink.sync())
		})
	}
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
	require.ErrorContains(t, sink.sync(), "write journal cursor checkpoint")
	require.ErrorContains(t, sink.maintainObservedAge(now.Add(25*time.Hour)), "write journal cursor checkpoint")
	inventory, err := sink.inspectRetention()
	require.NoError(t, err)
	require.Len(t, inventory.Files, 1)
	require.EqualValues(t, 1, inventory.Files[0].Entries)

	require.NoError(t, os.Remove(cursorPath))
	require.NoError(t, sink.sync())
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
	maintenanceDue, err := sink.appendRaw(fields.Payloads(), fields.BinaryFields(), observed.UnixMicro(), 1000)
	require.NoError(t, err)
	if maintenanceDue {
		require.NoError(t, sink.maintainAfterAppend())
	}
}
