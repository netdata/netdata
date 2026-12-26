// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestSupervisorDeadlineReaps(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	cmd := exec.Command("/bin/sh", "-c", "sleep 30 & wait")
	started := time.Now()
	require.ErrorIs(t, supervise(ctx, cmd, nil, nil), context.DeadlineExceeded)
	require.Less(t, time.Since(started), 3*time.Second)
	require.NotNil(t, cmd.ProcessState)
	require.ErrorIs(t, syscall.Kill(cmd.Process.Pid, 0), syscall.ESRCH)
}

func TestSupervisorWithoutKillCapability(t *testing.T) {
	if os.Getenv("NETDATA_JAVA_KILL_PROBE") == "1" {
		runtime.LockOSThread()
		header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
		var caps [2]unix.CapUserData
		if unix.Capget(&header, &caps[0]) != nil {
			os.Exit(21)
		}
		caps[0].Effective &^= 1 << unix.CAP_KILL
		caps[0].Permitted &^= 1 << unix.CAP_KILL
		if unix.Capset(&header, &caps[0]) != nil {
			os.Exit(22)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		cmd := exec.Command("/bin/sleep", "30")
		credentials := &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}}
		if supervise(ctx, cmd, credentials, nil) != context.DeadlineExceeded || cmd.ProcessState == nil || os.Geteuid() != 0 {
			os.Exit(23)
		}
		os.Exit(0)
	}
	if os.Getuid() != 0 {
		t.Skip("real supervisor capability test requires root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^TestSupervisorWithoutKillCapability$")
	cmd.Env = []string{"NETDATA_JAVA_KILL_PROBE=1"}
	require.NoError(t, cmd.Run())
}
