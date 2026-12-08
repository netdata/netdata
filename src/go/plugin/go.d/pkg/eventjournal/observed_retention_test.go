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
			t.Cleanup(func() { require.NoError(t, sink.close()) })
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
					require.Equal(t, strconv.FormatInt(now.Add(48*time.Hour).UnixMicro(), 10), string(row.Fields[sourceRealtimeField]))
				case "after clock correction":
					after = row.Realtime
					require.Equal(t, strconv.FormatInt(now.UnixMicro(), 10), string(row.Fields[sourceRealtimeField]))
				default:
					t.Fatalf("unexpected test row: %s", row.Fields["MESSAGE"])
				}
			}
			require.Equal(t, uint64(now.Add(48*time.Hour).UnixMicro()), before)
			require.Greater(t, after, before, "the corrected observation still gets a unique owner cursor")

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

			writeObservedTestRow(t, sink, now.Add(25*time.Hour), "after aged active rollover")
			inventory, err = sink.inspectRetention()
			require.NoError(t, err)
			require.Len(t, inventory.Files, 2)
			var newHead uint64
			for _, file := range inventory.Files {
				if file.Active {
					newHead = file.HeadRealtime
				}
			}
			require.Greater(t, newHead, after, "rollover preserves the cursor floor")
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

func writeObservedTestRow(t *testing.T, sink *sdkSink, observed time.Time, message string) {
	t.Helper()
	fields := Fields{}
	fields.AddString("MESSAGE", message)
	fields.AddInt(sourceRealtimeField, observed.UnixMicro())
	require.NoError(t, sink.writeRaw(fields.Payloads(), fields.BinaryFields(), observed.UnixMicro(), 1000))
}
