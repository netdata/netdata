// SPDX-License-Identifier: GPL-3.0-or-later

package taskidentity

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProcStatIdentity(t *testing.T) {
	line := "31 (handler ) (worker)) S " + strings.Repeat("0 ", 18) + "1345 0\n"
	stat := parseTaskStat([]byte(line))
	require.NoError(t, stat.Err)
	require.EqualValues(t, 1345, stat.Start)
	require.Equal(t, "handler ) (worker)", stat.Comm)
	require.False(t, stat.Gone)
	require.True(t, parseTaskStat([]byte(strings.Replace(line, ") S ", ") Z ", 1))).Gone)
	require.Error(t, parseTaskStat([]byte("31 (truncated) R 1")).Err)
}

func TestProcStatThreadGroupAfterLeaderExits(t *testing.T) {
	// Captured from a Linux pthread_exit fixture while a worker remained
	// blocked, then after the worker exited and before the parent reaped it.
	liveGroup := parseTaskStat([]byte("14 (leader-exit) Z 13 1 1 0 -1 4227148 54 0 0 0 0 0 0 0 20 0 2 0 31486"))
	exitedGroup := parseTaskStat([]byte("14 (leader-exit) Z 13 1 1 0 -1 4227148 57 0 0 0 0 0 0 0 20 0 1 0 31486"))

	require.NoError(t, liveGroup.Err)
	require.NoError(t, exitedGroup.Err)
	require.Equal(t, exitedGroup.Start, liveGroup.Start)
	require.True(t, liveGroup.Gone, "the leader thread is a zombie")
	require.False(t, liveGroup.ProcessGone(), "the worker keeps the process alive")
	require.True(t, exitedGroup.ProcessGone(), "the last worker has exited")
}
