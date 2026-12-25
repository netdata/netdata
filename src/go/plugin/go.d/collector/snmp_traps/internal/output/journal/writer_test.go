// SPDX-License-Identifier: GPL-3.0-or-later

package journal

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/model"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal/journaltest"
)

const testRotationSize = 200 * 1024 * 1024

type staticHostProvider struct {
	machineID sdkjournal.UUID
	bootID    sdkjournal.UUID
	nextMono  atomic.Uint64
}

func newTestHostProvider() *staticHostProvider {
	machineID, err := sdkjournal.ParseUUID("00112233445566778899aabbccddeeff")
	if err != nil {
		panic(err)
	}
	bootID, err := sdkjournal.ParseUUID("ffeeddccbbaa99887766554433221100")
	if err != nil {
		panic(err)
	}
	p := &staticHostProvider{
		machineID: machineID,
		bootID:    bootID,
	}
	p.nextMono.Store(999)
	return p
}

func (p *staticHostProvider) MachineID() sdkjournal.UUID { return p.machineID }
func (p *staticHostProvider) BootID() sdkjournal.UUID    { return p.bootID }
func (p *staticHostProvider) MonotonicUsec() uint64      { return p.nextMono.Add(1) }

func openTestWriter(t testing.TB, dir string, report output.OutcomeReporter) *Writer {
	t.Helper()
	writer := New(
		dir,
		eventjournal.Policy{
			RotationSize: testRotationSize,
		},
		newTestHostProvider(),
		Options{
			Report: report,
		},
	)
	require.NoError(t, writer.Open(t.Context()))
	return writer
}

func withLogDir(t *testing.T, dir string) {
	t.Helper()
	old := buildinfo.LogDir
	buildinfo.LogDir = dir
	t.Cleanup(func() { buildinfo.LogDir = old })
}

func TestJournalLayout(t *testing.T) {
	logDir := filepath.Join(t.TempDir(), "log")
	withLogDir(t, logDir)

	assert.Equal(t, filepath.Join(logDir, "traps"), BaseRoot())
	assert.Equal(t, filepath.Join(logDir, "traps", "local"), Root("local"))
}

func TestValidateLogRoot(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	withLogDir(t, missing)
	assert.EqualError(t, ValidateLogRoot(), "Netdata log directory "+missing+
		" does not exist; direct SNMP trap journals require a usable Netdata log directory")

	file := filepath.Join(t.TempDir(), "log")
	require.NoError(t, os.WriteFile(file, nil, 0o640))
	withLogDir(t, file)
	assert.EqualError(t, ValidateLogRoot(), "Netdata log path "+file+" is not a directory")

	withLogDir(t, t.TempDir())
	assert.NoError(t, ValidateLogRoot())
}

func TestOpenCreatesTrapJournal(t *testing.T) {
	dir := t.TempDir()
	writer := openTestWriter(t, dir, nil)
	require.NoError(t, writer.Close())

	files, err := filepath.Glob(filepath.Join(dir, "*", "*.journal"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.True(t, strings.HasPrefix(filepath.Base(files[0]), "snmp-traps@"), "journal file = %s", files[0])
}

func TestOpenRequiresHost(t *testing.T) {
	writer := New(t.TempDir(), eventjournal.Policy{}, nil, Options{})
	assert.EqualError(t, writer.Open(t.Context()), "missing journal host provider")
	require.NoError(t, writer.Close())
}

func TestWriterRejectsEntriesAfterClose(t *testing.T) {
	writer := openTestWriter(t, t.TempDir(), nil)
	require.NoError(t, writer.Close())
	require.ErrorIs(t, writer.Open(t.Context()), output.ErrClosed)
	require.ErrorIs(t, writer.Write(&model.TrapEntry{}), output.ErrClosed)
}

func TestWriterCloseReturnsWorkerFailure(t *testing.T) {
	var outcomes []output.Outcome
	writer := openTestWriter(t, t.TempDir(), func(o output.Outcome) { outcomes = append(outcomes, o) })
	require.NoError(t, writer.Write(nil))

	require.ErrorIs(t, writer.Close(), errNilEntry)
	assert.Equal(t, []output.Outcome{{
		Backend:       output.BackendJournal,
		Stage:         output.StageWorker,
		FailedEntries: 1,
		Err:           errNilEntry,
		Authoritative: true,
	}}, outcomes)
}

// A trap job runs for months, so its journal has to go on after a failure without a restart of the job.
func TestWriterRecordsAgainAfterFailure(t *testing.T) {
	dir := t.TempDir()
	failed := make(chan output.Outcome, 1)
	writer := openTestWriter(t, dir, func(o output.Outcome) { failed <- o })
	binary := testTrapEntry()
	binary.Varbinds = []model.VarbindValue{
		{Name: "ifDescr", OID: "1.3.6.1.2.1.2.2.1.2.1", Type: "OctetString", Value: "a\nb"},
	}
	require.NoError(t, writer.Write(binary))
	require.NoError(t, writer.Write(nil))
	select {
	case o := <-failed:
		require.ErrorIs(t, o.Err, errNilEntry)
	case <-time.After(5 * time.Second):
		t.Fatal("the failure was not reported")
	}
	before := writer.BinaryEncodedFields()
	require.Positive(t, before)

	require.NoError(t, writer.Write(testTrapEntry()))
	assert.GreaterOrEqual(t, writer.BinaryEncodedFields(), before, "a counter metric must not go back")
	require.NoError(t, writer.Close())

	files, err := sdkjournal.DirectoryFiles(dir)
	require.NoError(t, err)
	var entries uint64
	for _, file := range files {
		reader, err := sdkjournal.OpenFile(file)
		require.NoError(t, err)
		entries += reader.Header().NEntries()
		require.NoError(t, reader.Close())
	}
	assert.EqualValues(t, 2, entries)
}

func TestWriterWritesTrapEntries(t *testing.T) {
	journaltest.RequireJournalctl(t)

	dir := t.TempDir()
	writer := openTestWriter(t, dir, nil)
	entry := testTrapEntry()
	entry.Varbinds = []model.VarbindValue{
		{Name: "ifDescr", OID: "1.3.6.1.2.1.2.2.1.2.1", Type: "OctetString", Value: "a\nb"},
	}
	require.NoError(t, writer.Write(entry))
	require.NoError(t, writer.Close())

	out := journaltest.RunJournalctl(t, dir, "TRAP_CATEGORY=security")
	assert.Contains(t, out, `"TRAP_OID":"1.3.6.1.6.3.1.1.5.1"`)
	assert.Positive(t, writer.BinaryEncodedFields())
}

func TestWriterError(t *testing.T) {
	other := errors.New("other")

	tests := map[string]struct {
		err  error
		want error
	}{
		"nil":        {err: nil, want: nil},
		"queue full": {err: eventjournal.ErrQueueFull, want: output.ErrQueueFull},
		"closed":     {err: eventjournal.ErrClosed, want: output.ErrClosed},
		"other":      {err: other, want: other},
		"joined": {
			err:  errors.Join(eventjournal.ErrClosed, other),
			want: errors.Join(output.ErrClosed, other),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, writerError(tc.err))
		})
	}
}

func testTrapEntry() *model.TrapEntry {
	return &model.TrapEntry{
		JobName:               "local",
		ReportType:            model.ReportTypeTrap,
		ReceivedRealtimeUsec:  time.Now().UnixMicro(),
		ReceivedMonotonicUsec: 1000,
		TrapOID:               "1.3.6.1.6.3.1.1.5.1",
		Category:              "security",
		Severity:              "warning",
		Message:               "trap",
		SourceIP:              "192.0.2.1",
		SourceUDPPeer:         "192.0.2.1:162",
		PduType:               model.PduTypeTrap,
		SnmpVersion:           model.SnmpVersionV2c,
	}
}
