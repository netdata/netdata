// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestWorkerExitsWithSupervisor(t *testing.T) {
	const stalled = "echo $$; exec /bin/sleep 4"
	switch stage := os.Getenv("NETDATA_JAVA_SUPERVISOR_PROBE"); stage {
	case "worker":
		// Force the same handoff as a worker scheduled off the leader thread.
		runtime.LockOSThread()
		execProbe := func() {
			_ = execSupervised("/bin/sh", []string{"sh", "-c", stalled})
			os.Exit(2)
		}
		if unix.Gettid() == os.Getpid() {
			go execProbe()
			select {}
		}
		execProbe()
	case "before-exec", "after-exec":
		runtime.LockOSThread()
		cmd := exec.Command("/bin/sh", "-c", stalled)
		if stage == "after-exec" {
			cmd = exec.Command("/proc/self/exe", "-test.run=^TestWorkerExitsWithSupervisor$")
			cmd.Env = []string{"NETDATA_JAVA_SUPERVISOR_PROBE=worker"}
		}
		cmd.Stdout = os.Stdout
		var credentials *syscall.Credential
		if os.Geteuid() == 0 {
			credentials = &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}}
		}
		_ = supervise(context.Background(), cmd, credentials, nil)
		os.Exit(1)
	}

	// Adopt the worker so we can inspect its exit without polling a reusable PID.
	require.NoError(t, unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0))
	for _, stage := range []string{"before-exec", "after-exec"} {
		t.Run(stage, func(t *testing.T) { checkWorkerExit(t, stage) })
	}
}

func checkWorkerExit(t *testing.T, stage string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	supervisor := exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^TestWorkerExitsWithSupervisor$")
	supervisor.Env = []string{"NETDATA_JAVA_SUPERVISOR_PROBE=" + stage}
	out, err := supervisor.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, supervisor.Start())
	line, err := bufio.NewReader(out).ReadString('\n')
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	require.NoError(t, err)
	require.Positive(t, pid)
	require.NoError(t, supervisor.Process.Kill())
	require.Error(t, supervisor.Wait())

	var status unix.WaitStatus
	for {
		_, err = unix.Wait4(pid, &status, 0, nil)
		if err != unix.EINTR {
			break
		}
	}
	require.NoError(t, err)
	require.Equal(t, syscall.SIGKILL, status.Signal(), "worker survived supervisor loss")
}

func TestWorkerPrivilegesDropped(t *testing.T) {
	if os.Getenv("NETDATA_JAVA_PRIVILEGE_PROBE") == "1" {
		if err := checkPrivilegesDropped(); err != nil {
			os.Exit(23)
		}
		os.Exit(0)
	}
	if os.Getuid() != 0 {
		t.Skip("real credential-drop test requires root")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	require.NoError(t, unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0))
	cmd := exec.Command("/proc/self/exe", "-test.run=^TestWorkerPrivilegesDropped$")
	cmd.Env = []string{"NETDATA_JAVA_PRIVILEGE_PROBE=1"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}}}
	require.NoError(t, cmd.Run())
}
