// SPDX-License-Identifier: GPL-3.0-or-later

//go:build unix

package eventjournal

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readTruncated reads a journal file that shrinks while it is mapped. Its pages then give the same fault as a disk that
// cannot read them.
func readTruncated(t *testing.T, path string) error {
	t.Helper()
	reader, err := sdkjournal.OpenFile(path)
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	require.NoError(t, os.Truncate(path, 0))
	for {
		if err := reader.Next(); err != nil {
			return err
		}
		if _, err := reader.GetEntry(); err != nil {
			return err
		}
	}
}

func TestLogsHandlerSurvivesUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	writeTestStream(t, dir, "local", "event", "test")
	path := streamFiles(t, filepath.Join(dir, "local"))[0]
	handler := NewLogsHandler(testLogsConfig(dir))
	run := handler.run
	handler.run = func(string, []byte, sdkjournal.NetdataFunctionRunOptions) (map[string]any, error) {
		return nil, readTruncated(t, path)
	}
	resp := handler.HandleRaw(t.Context(), rawRequest("logs", false, `{}`))
	assert.Equal(t, 503, resp.Status)
	assert.Equal(t, "Test event logs query failed: "+errJournalFault.Error(), resp.Message)

	handler.run = run
	resp = handler.HandleRaw(t.Context(), rawRequest("logs", false, `{}`))
	assert.NotEmpty(t, resp.RawResponse, "the next query works: %s", resp.Message)
}

func TestCatchFaultPassesOtherPanicsAndErrors(t *testing.T) {
	assert.NoError(t, catchFault(func() error { return nil }))
	errRead := errors.New("read failed")
	assert.Equal(t, errRead, catchFault(func() error { return errRead }))
	assert.PanicsWithValue(t, "defect", func() { _ = catchFault(func() error { panic("defect") }) })
	assert.Panics(t, func() {
		_ = catchFault(func() error {
			var event *testEvent
			return event.err
		})
	}, "a nil pointer is a defect, not a fault of the disk")
}
