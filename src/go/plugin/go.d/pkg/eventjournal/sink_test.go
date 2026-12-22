// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal/journaltest"
)

const (
	testSource = "test-events"

	journalCompatibleSealed       = 1 << 0
	journalIncompatibleCompact    = 1 << 4
	journalIncompatibleCompressed = (1 << 0) | (1 << 1) | (1 << 3)
)

var testPolicy = Policy{
	RotationSize: 200 * bytesPerMB,
}

func openTestWriter(t *testing.T, dir string) *Writer[*testEvent] {
	t.Helper()
	writer, err := OpenWriter(t.Context(), WriterConfig[*testEvent]{
		Dir:            dir,
		Source:         testSource,
		Policy:         testPolicy,
		RetentionScope: MachineRetention,
		Host:           newTestHost(),
		Encoder:        testEncoder{},
	})
	require.NoError(t, err)
	return writer
}

func TestOpenWriterRequiresEncoderAndHost(t *testing.T) {
	_, err := OpenWriter(t.Context(), WriterConfig[*testEvent]{
		Dir:    t.TempDir(),
		Source: testSource,
		Host:   newTestHost(),
	})
	assert.EqualError(t, err, "eventjournal: nil encoder")

	_, err = OpenWriter(t.Context(), WriterConfig[*testEvent]{
		Dir:     t.TempDir(),
		Source:  testSource,
		Encoder: testEncoder{},
	})
	assert.EqualError(t, err, "missing journal host provider")
}

func TestOpenWriterCreatesJournalEagerly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "events", "local")
	writer := openTestWriter(t, dir)
	defer func() { assert.NoError(t, writer.Close()) }()

	sink := writer.sink.(*sdkSink)
	journalDir := sink.log.JournalDirectory()
	activePath := sink.log.ActivePath()

	assert.Equal(t, filepath.Join(dir, newTestHost().MachineID().String()), journalDir)
	assert.DirExists(t, journalDir)
	assert.FileExists(t, activePath)
	assert.True(t, strings.HasPrefix(filepath.Base(activePath), testSource+"@"), "active journal path = %s", activePath)
}

func TestOpenWriterExcludesCompetingOwners(t *testing.T) {
	const childPathEnv = "NETDATA_TEST_EVENTJOURNAL_LOCK_DIR"
	cfg := WriterConfig[*testEvent]{
		Dir:     os.Getenv(childPathEnv),
		Source:  testSource,
		Host:    newTestHost(),
		Encoder: testEncoder{},
	}
	if cfg.Dir != "" {
		_, err := OpenWriter(t.Context(), cfg)
		require.ErrorIs(t, err, ErrStreamBusy)
		return
	}

	cfg.Dir = t.TempDir()
	first, err := OpenWriter(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })
	require.NoError(t, first.Start())
	require.NoError(t, first.Write(newTestEvent("incumbent event")))
	require.NoError(t, first.Flush())

	otherHost := newTestHost()
	otherHost.machineID[0] ^= 0x80
	conflicting := cfg
	conflicting.Host = otherHost
	_, err = OpenWriter(t.Context(), conflicting)
	require.ErrorIs(t, err, ErrStreamBusy)
	assert.NoDirExists(t, filepath.Join(cfg.Dir, otherHost.MachineID().String()))

	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestOpenWriterExcludesCompetingOwners$")
	cmd.Env = append(os.Environ(), childPathEnv+"="+cfg.Dir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)

	other := cfg
	other.Dir = t.TempDir()
	independent, err := OpenWriter(t.Context(), other)
	require.NoError(t, err)
	require.NoError(t, independent.Close())

	require.NoError(t, first.Close())
	takeover, err := OpenWriter(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = takeover.Close() })
	require.NoError(t, takeover.Start())
	require.NoError(t, takeover.Write(newTestEvent("successor event")))
	require.NoError(t, takeover.Close())

	inventory, err := sdkjournal.InspectRootRetention(cfg.Dir, testSource)
	require.NoError(t, err)
	var entries uint64
	for _, file := range inventory.Files {
		entries += file.Entries
	}
	require.EqualValues(t, 2, entries, "both writers' flushed data survives sequential takeover")
}

func TestOpenWriterFailedOpenReleasesOwnership(t *testing.T) {
	cfg := WriterConfig[*testEvent]{
		Dir:     t.TempDir(),
		Source:  testSource,
		Host:    &testHost{},
		Encoder: testEncoder{},
	}
	_, err := OpenWriter(t.Context(), cfg)
	require.ErrorContains(t, err, "strict identity requires machine id")

	cfg.Host = newTestHost()
	writer, err := OpenWriter(t.Context(), cfg)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
}

func TestRetentionScopeAcrossMachineIDs(t *testing.T) {
	for name, scope := range map[string]RetentionScope{
		"owner": OwnerRetention, "legacy": MachineRetention,
	} {
		t.Run(name, func(t *testing.T) {
			for _, limit := range []string{"age", "size"} {
				t.Run(limit, func(t *testing.T) {
					cfg := WriterConfig[*testEvent]{
						Dir:            t.TempDir(),
						Source:         testSource,
						Host:           newTestHost(),
						Encoder:        testEncoder{},
						RetentionScope: scope,
					}
					writer, err := OpenWriter(t.Context(), cfg)
					require.NoError(t, err)
					t.Cleanup(func() { _ = writer.Close() })
					require.NoError(t, writer.Start())
					event := newTestEvent("prior machine")
					event.realtime = time.Now().Add(-time.Hour).UnixMicro()
					require.NoError(t, writer.Write(event))
					require.NoError(t, writer.Close())

					oldFiles, err := filepath.Glob(filepath.Join(cfg.Dir, cfg.Host.MachineID().String(), "*.journal"))
					require.NoError(t, err)
					require.Len(t, oldFiles, 1)
					if limit == "age" {
						cfg.Policy.MaxDuration = time.Minute
					} else {
						stat, err := os.Stat(oldFiles[0])
						require.NoError(t, err)
						cfg.Policy.MaxSize = uint64(stat.Size())
					}
					nextHost := newTestHost()
					nextHost.machineID[0] ^= 0x80
					cfg.Host = nextHost

					successor, err := OpenWriter(t.Context(), cfg)
					require.NoError(t, err)
					t.Cleanup(func() { _ = successor.Close() })
					require.NoError(t, successor.Start())
					require.NoError(t, successor.Write(newTestEvent("next machine")))
					require.NoError(t, successor.Flush())

					if scope == OwnerRetention {
						require.NoFileExists(t, oldFiles[0])
					} else {
						require.FileExists(t, oldFiles[0], "SNMP's legacy scope preserves old-machine history")
					}
					require.NoError(t, successor.Close())
				})
			}
		})
	}
}

// A Function query keeps the files it reads mapped. The worker stops the stream at the first error, so rotation and
// retention have to succeed on a mapped file too. Every write mode has its own deletion path.
func TestRetentionRemovesFilesMappedByReaders(t *testing.T) {
	modes := map[string]struct {
		scope               RetentionScope
		uniqueOwnerRealtime bool
	}{
		"owner":                 {scope: OwnerRetention},
		"unique owner realtime": {scope: OwnerRetention, uniqueOwnerRealtime: true},
		"machine":               {scope: MachineRetention},
	}
	limits := map[string]Policy{
		"size": {MaxSize: 1, RotationDuration: time.Minute}, // Only the active file may exceed the size limit.
		"age":  {MaxDuration: time.Hour, RotationDuration: time.Minute},
	}

	for modeName, mode := range modes {
		for limitName, policy := range limits {
			t.Run(modeName+"/"+limitName, func(t *testing.T) {
				dir := t.TempDir()
				sink, err := openSDKSink(t.Context(), dir, testSource, policy, mode.scope, newTestHost(), mode.uniqueOwnerRealtime)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, sink.close()) })

				// Each row is past the age limit and rotates the file of the previous one.
				expired := time.Now().Add(-3 * time.Hour)
				for i := range 4 {
					writeObservedTestRow(t, sink, expired.Add(time.Duration(i)*2*time.Minute), fmt.Sprintf("expired row %d", i))
					require.NoError(t, sink.sync())
					mapJournalFile(t, sink.log.ActivePath())
					require.NoError(t, sink.sweepRetention(), "sweep with %d mapped files", i+1)
				}
				writeObservedTestRow(t, sink, time.Now(), "current row")
				require.NoError(t, sink.sync())
				require.NoError(t, sink.sweepRetention())

				files, err := filepath.Glob(filepath.Join(dir, "*", "*.journal"))
				require.NoError(t, err)
				var rows []string
				for _, file := range files {
					row, err := mapJournalFile(t, file).GetEntry()
					require.NoError(t, err)
					rows = append(rows, string(row.Fields["MESSAGE"]))
				}
				require.Contains(t, rows, "current row", "recording goes on")
				// The machine mode names its first file by the time it was created, so that file is not past the age limit.
				for i := 1; i < 4; i++ {
					require.NotContains(t, rows, fmt.Sprintf("expired row %d", i), "retention removed the mapped file")
				}
			})
		}
	}
}

// mapJournalFile reads the first entry the way a Function query does and keeps the file open until the test ends.
func mapJournalFile(t *testing.T, path string) *sdkjournal.Reader {
	t.Helper()
	reader, err := sdkjournal.OpenFile(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	require.NoError(t, reader.Next())
	stats := reader.AccessStats()
	require.Equal(t, sdkjournal.ReaderAccessMmap, stats.SelectedAccessMode)
	require.NotZero(t, stats.ActiveWindows)
	return reader
}

func TestWriterReportsImplicitOwnerRetentionFailure(t *testing.T) {
	for _, operation := range []string{"rotation", "close"} {
		t.Run(operation, func(t *testing.T) {
			cfg := WriterConfig[*testEvent]{
				Dir:     t.TempDir(),
				Source:  testSource,
				Host:    newTestHost(),
				Encoder: testEncoder{},
				Policy:  Policy{MaxSize: 64 * bytesPerMB, RotationDuration: 5 * time.Minute},
			}
			writer, err := OpenWriter(t.Context(), cfg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = writer.Close() })
			require.NoError(t, writer.Start())
			first := newTestEvent("first event")
			require.NoError(t, writer.Write(first))
			require.NoError(t, writer.Flush())

			// A machine ID names a directory. Simulate an obstructed retention
			// inventory after opening an otherwise healthy stream.
			foreignMachineID := cfg.Host.MachineID()
			foreignMachineID[0] ^= 0x80
			obstruction := filepath.Join(cfg.Dir, foreignMachineID.String())
			require.NoError(t, os.WriteFile(obstruction, nil, 0o640))
			if operation == "rotation" {
				next := newTestEvent("rotate the stream")
				next.realtime = first.realtime + (10 * time.Minute).Microseconds()
				require.NoError(t, writer.Write(next))
				err = writer.Flush()
				require.ErrorContains(t, err, "unexpected root entry")
				require.NoError(t, os.Remove(obstruction))
			}
			closed := writer.Close()
			require.ErrorContains(t, closed, "unexpected root entry")
			require.Same(t, closed, writer.Close())
		})
	}
}

func TestWriterCreatesCompactUnsealedUncompressedJournal(t *testing.T) {
	writer := openTestWriter(t, t.TempDir())
	activePath := writer.sink.(*sdkSink).log.ActivePath()
	require.NoError(t, writer.Start())
	require.NoError(t, writer.Write(newTestEvent("compact flag entry")))
	require.NoError(t, writer.Close())

	r, err := sdkjournal.OpenFileWithOptions(activePath, sdkjournal.ReaderOptions{})
	require.NoError(t, err)
	defer r.Close()

	host := newTestHost()
	header := r.Header()
	assert.NotZero(t, header.IncompatibleFlags()&journalIncompatibleCompact)
	assert.Zero(t, header.IncompatibleFlags()&journalIncompatibleCompressed)
	assert.Zero(t, header.CompatibleFlags()&journalCompatibleSealed)
	assert.Equal(t, host.MachineID(), header.MachineID())
	assert.Equal(t, host.BootID(), header.TailEntryBootID())
	assert.Equal(t, uint64(1), header.NEntries())
}

func TestWriterCountsBinaryEncodedFields(t *testing.T) {
	writer := openTestWriter(t, t.TempDir())
	require.NoError(t, writer.Start())
	require.NoError(t, writer.Write(&testEvent{
		message:  "hello\nworld",
		kind:     "x\ny",
		realtime: 1000,
	}))
	require.NoError(t, writer.Write(&testEvent{
		message:  "plain",
		kind:     "plain",
		realtime: 2000,
	}))
	require.NoError(t, writer.Flush())

	assert.Equal(t, uint64(1), writer.BinaryEncodedFields(), "MESSAGE is not counted")
	require.NoError(t, writer.Close())
}

func TestWriterJournalIsQueryable(t *testing.T) {
	journaltest.RequireJournalctl(t)

	dir := t.TempDir()
	writer := openTestWriter(t, dir)
	require.NoError(t, writer.Start())
	require.NoError(
		t,
		writer.Write(&testEvent{
			message:  "queryable entry",
			kind:     "security",
			realtime: time.Now().UnixMicro(),
		}),
	)
	require.NoError(t, writer.Flush())

	out := journaltest.RunJournalctl(t, dir, "EVENT_KIND=security")
	assert.Contains(t, out, "queryable entry")
	require.NoError(t, writer.Close())
}

func TestWriterCWE117InjectionNotQueryableAsField(t *testing.T) {
	journaltest.RequireJournalctl(t)

	dir := t.TempDir()
	writer := openTestWriter(t, dir)
	require.NoError(t, writer.Start())
	require.NoError(t, writer.Write(&testEvent{
		message:  "real_value\nFAKE_FIELD=spoofed",
		kind:     "other\nFAKE_KIND=spoofed",
		realtime: time.Now().UnixMicro(),
	}))
	require.NoError(t, writer.Close())

	assert.Empty(t, strings.TrimSpace(journaltest.RunJournalctlAllowEmpty(t, dir, "FAKE_FIELD=spoofed")))
	assert.Empty(t, strings.TrimSpace(journaltest.RunJournalctlAllowEmpty(t, dir, "FAKE_KIND=spoofed")))
}

func TestWriterTickerFlushesWithoutExplicitFlush(t *testing.T) {
	journaltest.RequireJournalctl(t)

	dir := t.TempDir()
	writer := openTestWriter(t, dir)
	writer.flushInterval = 100 * time.Millisecond
	require.NoError(t, writer.Start())

	const want = 5
	for range want {
		require.NoError(
			t,
			writer.Write(&testEvent{
				message:  "ticker",
				kind:     "ticker",
				realtime: time.Now().UnixMicro(),
			}),
		)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var count int
	for ctx.Err() == nil {
		count = journalctlRowCount(ctx, dir, "EVENT_KIND=ticker", `"EVENT_KIND"`)
		if count >= want {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	require.GreaterOrEqualf(t, count, want, "ticker did not flush %d entries without an explicit Flush", want)
	require.NoError(t, writer.Close())
}

func journalctlRowCount(ctx context.Context, dir, match, field string) int {
	out, _ := exec.CommandContext(ctx, "journalctl", "--directory="+dir, match, "-o", "json", "--no-pager").
		CombinedOutput()
	return strings.Count(string(out), field)
}
