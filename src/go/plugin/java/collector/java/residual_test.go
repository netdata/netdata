// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestResidualPIDsWithoutState(t *testing.T) {
	if _, err := procfs.BootID(procfs.Root); err != nil {
		t.Skip("requires the procfs of this system")
	}
	dir := t.TempDir()
	for name, stateDir := range map[string]string{
		"no directory": filepath.Join(dir, "missing", "java"),
		"no file":      dir,
	} {
		t.Run(name, func(t *testing.T) {
			pids, err := ResidualPIDs(stateDir)
			require.NoError(t, err)
			assert.Empty(t, pids)
		})
	}
}

func TestResidualPIDsIgnoresStateOfAnEarlierBoot(t *testing.T) {
	if _, err := procfs.BootID(procfs.Root); err != nil {
		t.Skip("requires the procfs of this system")
	}
	dir := filepath.Join(t.TempDir(), "java")
	saveEditedState(t, dir, func(state map[string]any) { state["version"] = protocol.Version + 1 })

	pids, err := ResidualPIDs(dir)
	require.NoError(t, err)
	assert.Empty(t, pids)
}

func TestResidualPIDsListsLiveLoads(t *testing.T) {
	bootID, err := procfs.BootID(procfs.Root)
	if err != nil {
		t.Skip("requires the procfs of this system")
	}
	self := protocol.Process{
		PID:         os.Getpid(),
		BootID:      bootID,
		UID:         10001,
		GID:         10001,
		Application: "checkout",
		Eligible:    true,
	}
	self.StartTime, err = procfs.StartTime(procfs.Root, self.PID)
	require.NoError(t, err)
	predecessor := self
	predecessor.StartTime--

	for name, tc := range map[string]struct {
		process protocol.Process
		status  string
		bootID  string
		want    []int
	}{
		"attached":   {process: self, status: protocol.Attached, bootID: bootID, want: []int{self.PID}},
		"uncertain":  {process: self, status: protocol.Unknown, bootID: bootID, want: []int{self.PID}},
		"refused":    {process: self, status: protocol.Blocked, bootID: bootID},
		"exited":     {process: predecessor, status: protocol.Attached, bootID: bootID},
		"other boot": {process: self, status: protocol.Attached, bootID: testBootID},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "java")
			j, err := openJournal(dir, tc.bootID)
			require.NoError(t, err)
			defer j.close()
			tc.process.BootID = tc.bootID
			token, err := newToken()
			require.NoError(t, err)
			j.state.Attempts[tc.process.Instance()] = attempt{
				Process: tc.process,
				Token:   token,
				Status:  tc.status,
			}
			require.NoError(t, j.save())

			pids, err := ResidualPIDs(dir)
			require.NoError(t, err)
			assert.Equal(t, tc.want, pids)
		})
	}
}
