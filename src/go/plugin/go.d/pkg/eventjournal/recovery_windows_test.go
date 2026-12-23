// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"encoding/binary"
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

func lockJournalByte(t *testing.T, f *os.File, offset uint64) {
	t.Helper()
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	lock := windows.Overlapped{Offset: uint32(offset), OffsetHigh: uint32(offset >> 32)}
	require.NoError(t, windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &lock))
}

// A byte-range lock lets the file open but prevents the header read.
func TestOpenWaitsForLockedHeader(t *testing.T) {
	tc := retentionModes["machine"]
	dir, active := abandonedStream(t, tc)
	before := directoryContent(t, dir)
	f, err := os.Open(active)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	lockJournalByte(t, f, 0)
	_, err = openSDKSink(t.Context(), dir, testSource, Policy{MaxSize: 1}, tc.scope, newTestHost(), false)
	require.ErrorIs(t, err, windows.ERROR_LOCK_VIOLATION)
	assert.True(t, IsStorageFailure(err))
	require.NoError(t, f.Close())
	require.Equal(t, before, directoryContent(t, dir))
	sink := tc.open(t, dir, testPolicy)
	require.NoError(t, sink.close())
}

// If either header used to size an archive is inaccessible, the SDK
// falls back to its preallocated length and can prune a healthy archive.
func TestOpenWaitsForArchiveHeaders(t *testing.T) {
	for _, part := range []string{"journal", "tail object"} {
		t.Run(part, func(t *testing.T) {
			tc := retentionModes["machine"]
			dir := t.TempDir()
			policy := Policy{RotationDuration: time.Minute, RotationSize: 8 << 20, MaxSize: 4 << 20}
			sink := tc.open(t, dir, policy)
			writeExpiredRows(t, sink, func() {})
			require.NoError(t, sink.close())
			files := streamFiles(t, dir)
			require.Len(t, files, 4)
			f, err := openJournalFile(files[2])
			require.NoError(t, err)
			t.Cleanup(func() { _ = f.Close() })
			info, err := f.Stat()
			require.NoError(t, err)
			require.Greater(t, uint64(info.Size()), policy.MaxSize)

			// Lock a byte beyond the sequence fields or in the last object header.
			offset := uint64(200)
			if part == "tail object" {
				var raw [8]byte
				_, err = f.ReadAt(raw[:], 136)
				require.NoError(t, err)
				offset = binary.LittleEndian.Uint64(raw[:])
				require.Positive(t, offset)
			}
			lockJournalByte(t, f, offset)
			sink, err = openSDKSink(t.Context(), dir, testSource, policy, tc.scope, newTestHost(), false)
			require.NoError(t, f.Close())
			if sink != nil {
				require.NoError(t, sink.close())
			}
			assert.ErrorIs(t, err, windows.ERROR_LOCK_VIOLATION)
			assert.True(t, IsStorageFailure(err))
			require.ElementsMatch(t, files, streamFiles(t, dir))
			sink = tc.open(t, dir, policy)
			require.NoError(t, sink.close())
			assert.Len(t, streamMessages(t, dir), 4)
		})
	}
}

// A retained owner file is no longer in the SDK inventory. Only its
// sequence is needed to continue after a failed replacement.
func TestOwnerRecoveryLockedFile(t *testing.T) {
	for name, offset := range map[string]uint64{"sequence": 160, "after sequence": 200} {
		t.Run(name, func(t *testing.T) {
			tc := retentionModes["owner"]
			dir, last := failedReplacement(t, tc)
			path := setAsideFiles(t, dir)[0]
			f, err := openJournalFile(path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = f.Close() })
			lockJournalByte(t, f, offset)
			sink, err := openSDKSink(t.Context(), dir, testSource, testPolicy, tc.scope, newTestHost(), false)
			require.NoError(t, f.Close())
			if offset == 160 {
				if sink != nil {
					require.NoError(t, sink.close())
				}
				require.ErrorIs(t, err, windows.ERROR_LOCK_VIOLATION)
				sink = tc.open(t, dir, testPolicy)
			} else {
				require.NoError(t, err)
			}
			writeObservedTestRow(t, sink, time.Now(), "after retry")
			require.NoError(t, sink.sync())
			head, tail, _ := journalPosition(t, sink.log.ActivePath())
			require.NoError(t, sink.close())
			assert.Equal(t, last.id, tail.id)
			assert.Equal(t, last.seqnum+1, head)
		})
	}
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
