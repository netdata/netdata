// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A handle without delete sharing, which os.Open gives, blocks the deletion and the rename on every Windows version.
func TestRetentionKeepsFilesThatCannotBeRenamed(t *testing.T) {
	forEachRetention(t, func(t *testing.T, tc retentionTestCase) {
		dir := t.TempDir()
		var handles []*os.File
		release := func() {
			for _, handle := range handles {
				require.NoError(t, handle.Close())
			}
			handles = nil
		}
		t.Cleanup(release)
		hold := func(path string) {
			handle, err := os.Open(path)
			require.NoError(t, err)
			handles = append(handles, handle)
		}

		var sink *sdkSink
		if tc.scope == MachineRetention {
			// This mode does not rename its active file, so a rotation meets the held file.
			sink = tc.open(t, dir, tc.policy)
			writeExpiredRows(t, sink, func() { hold(sink.log.ActivePath()) })
		} else {
			sink = tc.open(t, dir, Policy{RotationDuration: time.Minute})
			writeExpiredRows(t, sink, func() {})
			require.NoError(t, sink.close())
			for _, file := range streamFiles(t, dir) {
				hold(file)
			}
			sink = tc.open(t, dir, tc.policy)
		}
		writeObservedTestRow(t, sink, time.Now(), "current row")
		require.NoError(t, sink.sweepRetention())
		require.True(t, sink.filesInUse())
		require.Subset(t, streamMessages(t, dir), []string{"expired row 1", "current row"})
		requireEvictedRows(t, sink, tc, 0)

		release()
		require.NoError(t, sink.sweepRetention())
		require.False(t, sink.filesInUse())
		require.Contains(t, streamMessages(t, dir), "current row")
		requireNoExpiredRows(t, dir)
		requireEvictedRows(t, sink, tc, 4)
		requireOnlyStreamFiles(t, dir)
		require.NoError(t, sink.close())
	})
}
