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

// probeEnv makes a test act as the separate process that it starts through probeCommand.
const probeEnv = "NETDATA_JAVA_TEST_PROBE"

func probeCommand(ctx context.Context, test, probe string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^"+test+"$")
	cmd.Env = []string{probeEnv + "=" + probe}
	return cmd
}

func nobody() *syscall.Credential {
	return &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}}
}

func TestSuperviseReapsAtDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	cmd := exec.Command("/bin/sh", "-c", "sleep 30 & wait")
	started := time.Now()
	require.ErrorIs(t, supervise(ctx, cmd, nil, nil), context.DeadlineExceeded)
	require.Less(t, time.Since(started), 3*time.Second)
	require.NotNil(t, cmd.ProcessState)
	require.ErrorIs(t, syscall.Kill(-cmd.Process.Pid, 0), syscall.ESRCH, "the process group must be gone")
}

func TestSuperviseWithoutKillCapability(t *testing.T) {
	const (
		test           = "TestSuperviseWithoutKillCapability"
		dropCapability = "drop-capability"
		supervisor     = "supervisor"
	)
	switch os.Getenv(probeEnv) {
	case dropCapability:
		// Capabilities belong to a thread. Only a new program lacks them on all of its threads.
		runtime.LockOSThread()
		if unix.Prctl(unix.PR_CAPBSET_DROP, unix.CAP_KILL, 0, 0, 0) == nil {
			cmd := probeCommand(context.Background(), test, supervisor)
			_ = syscall.Exec(cmd.Path, cmd.Args, cmd.Env)
		}
		os.Exit(21)
	case supervisor:
		os.Exit(superviseWithoutKillCapability())
	}
	if os.Getuid() != 0 {
		t.Skip("real supervisor capability test requires root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, probeCommand(ctx, test, dropCapability).Run())
}

// superviseWithoutKillCapability returns a distinct exit code for each failure.
func superviseWithoutKillCapability() int {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var caps [2]unix.CapUserData
	if unix.Capget(&header, &caps[0]) != nil || caps[0].Effective&(1<<unix.CAP_KILL) != 0 {
		return 22
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	cmd := exec.Command("/bin/sleep", "30")
	if supervise(ctx, cmd, nobody(), nil) != context.DeadlineExceeded || cmd.ProcessState == nil || os.Geteuid() != 0 {
		return 23
	}
	return 0
}
