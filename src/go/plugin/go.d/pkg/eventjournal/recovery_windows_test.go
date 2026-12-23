// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// A program that shares nothing, such as some backup tools, makes a healthy file unreadable for a while.
func TestOpenKeepsFileInUse(t *testing.T) {
	for name, tc := range retentionModes {
		t.Run(name, func(t *testing.T) {
			dir, active := abandonedStream(t, tc)
			before := directoryContent(t, dir)
			path, err := windows.UTF16PtrFromString(active)
			require.NoError(t, err)
			handle, err := windows.CreateFile(path, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
			require.NoError(t, err)

			sw := newTestSharedWriter(dir, testPolicy, nil, nil)
			sw.cfg.RetentionScope = tc.scope
			sw.cfg.UniqueOwnerRealtime = tc.uniqueOwnerRealtime
			now := time.Now()
			sw.now = func() time.Time { return now }
			t.Cleanup(func() { _ = sw.Close() })
			err = sw.Open(t.Context())
			require.NoError(t, windows.CloseHandle(handle))
			require.ErrorIs(t, err, windows.ERROR_SHARING_VIOLATION)
			assert.True(t, IsStorageFailure(err))
			assert.ErrorIs(t, sw.Write(t.Context(), newTestEvent("blocked")), windows.ERROR_SHARING_VIOLATION)
			require.Equal(t, before, directoryContent(t, dir))

			now = now.Add(reopenInterval)
			require.NoError(t, sw.Write(t.Context(), newTestEvent("resumed")))
			require.NoError(t, sw.Close())
			assert.ElementsMatch(t, []string{"archived row 0", "archived row 1", "active row 0", "active row 1", "resumed"}, streamMessages(t, dir))
		})
	}
}

// A byte-range lock lets the file open but prevents the header read.
func TestOpenWaitsForLockedHeader(t *testing.T) {
	tc := retentionModes["machine"]
	dir, active := abandonedStream(t, tc)
	before := directoryContent(t, dir)
	f, err := os.Open(active)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	require.NoError(t, windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &windows.Overlapped{}))
	_, err = openSDKSink(t.Context(), dir, testSource, Policy{MaxSize: 1}, tc.scope, newTestHost(), false)
	require.ErrorIs(t, err, windows.ERROR_LOCK_VIOLATION)
	assert.True(t, IsStorageFailure(err))
	require.NoError(t, f.Close())
	require.Equal(t, before, directoryContent(t, dir))
	sink := tc.open(t, dir, testPolicy)
	require.NoError(t, sink.close())
}

// A damaged file that cannot be renamed yet does not stop the stream for good.
func TestOpenWaitsForDamagedFileInUse(t *testing.T) {
	for name, tc := range retentionModes {
		t.Run(name, func(t *testing.T) {
			dir, active := abandonedStream(t, tc)
			interruptAppend(t, active)
			handle, err := os.Open(active) // without delete sharing
			require.NoError(t, err)

			_, err = openSDKSink(t.Context(), dir, testSource, testPolicy, tc.scope, newTestHost(), tc.uniqueOwnerRealtime)
			require.ErrorIs(t, err, windows.ERROR_SHARING_VIOLATION)
			require.FileExists(t, active)
			require.Empty(t, setAsideFiles(t, dir))

			require.NoError(t, handle.Close())
			sink := tc.open(t, dir, testPolicy)
			require.Len(t, setAsideFiles(t, dir), 1)
			require.NoError(t, sink.close())
		})
	}
}
