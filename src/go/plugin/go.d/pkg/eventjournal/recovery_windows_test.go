// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"os"
	"testing"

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

			sink, err := openSDKSink(t.Context(), dir, testSource, testPolicy, tc.scope, newTestHost(), tc.uniqueOwnerRealtime)
			if tc.scope == OwnerRetention {
				require.ErrorIs(t, err, windows.ERROR_SHARING_VIOLATION)
			} else {
				require.NoError(t, err, "the SDK skips the file")
				require.NoError(t, sink.close())
			}
			require.NoError(t, windows.CloseHandle(handle))
			assert.Empty(t, setAsideFiles(t, dir))
			after := directoryContent(t, dir)
			for file, content := range before {
				assert.Equal(t, content, after[file], "%s", file)
			}

			sink = tc.open(t, dir, testPolicy)
			require.NoError(t, sink.close())
			assert.Subset(t, streamMessages(t, dir), []string{"active row 0", "active row 1"})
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
