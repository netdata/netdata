// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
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
	writer, err := OpenWriter(WriterConfig[*testEvent]{
		Dir:     dir,
		Source:  testSource,
		Policy:  testPolicy,
		Host:    newTestHost(),
		Encoder: testEncoder{},
	})
	require.NoError(t, err)
	return writer
}

func TestOpenWriterRequiresEncoderAndHost(t *testing.T) {
	_, err := OpenWriter(WriterConfig[*testEvent]{
		Dir:    t.TempDir(),
		Source: testSource,
		Host:   newTestHost(),
	})
	assert.EqualError(t, err, "eventjournal: nil encoder")

	_, err = OpenWriter(WriterConfig[*testEvent]{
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
