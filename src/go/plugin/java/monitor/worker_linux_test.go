// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestWorkerPrivilegesDropped(t *testing.T) {
	if os.Getenv(probeEnv) != "" {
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
	// Unlike the other capabilities, inheritable ones survive the change of user.
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var caps [2]unix.CapUserData
	require.NoError(t, unix.Capget(&header, &caps[0]))
	caps[0].Inheritable |= caps[0].Permitted & (1 << unix.CAP_KILL)
	require.NoError(t, unix.Capset(&header, &caps[0]))

	require.NoError(t, restrictThread())
	cmd := probeCommand(t.Context(), "TestWorkerPrivilegesDropped", "worker")
	require.NoError(t, supervise(t.Context(), cmd, nobody(), nil))
}

func TestWorkerExitsWithSupervisor(t *testing.T) {
	const (
		// The supervisor dies while its child still runs the first program.
		beforeExec = "before-exec"
		// The supervisor dies after the worker has replaced itself.
		afterExec = "after-exec"
		worker    = "worker"
	)
	switch probe := os.Getenv(probeEnv); probe {
	case worker:
		execOffLeaderThread()
	case beforeExec, afterExec:
		runtime.LockOSThread()
		cmd := exec.Command("/bin/sh", "-c", reportPIDAndStall)
		if probe == afterExec {
			cmd = probeCommand(context.Background(), "TestWorkerExitsWithSupervisor", worker)
		}
		cmd.Stdout = os.Stdout
		var credentials *syscall.Credential
		if os.Geteuid() == 0 {
			credentials = nobody()
		}
		_ = supervise(context.Background(), cmd, credentials, nil)
		os.Exit(1)
	}

	// Adopt the worker so we can inspect its exit without polling a reusable PID.
	require.NoError(t, unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0))
	for _, probe := range []string{beforeExec, afterExec} {
		t.Run(probe, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			supervisor := probeCommand(ctx, "TestWorkerExitsWithSupervisor", probe)
			pid := startAndReadPID(t, supervisor)
			require.NoError(t, supervisor.Process.Kill())
			require.Error(t, supervisor.Wait())
			require.Equal(t, syscall.SIGKILL, waitForExit(t, pid).Signal(), "worker survived supervisor loss")
		})
	}
}

const reportPIDAndStall = "echo $$; exec /bin/sleep 4"

// execOffLeaderThread forces the same handoff as a worker that Go schedules
// away from the thread its supervisor created.
func execOffLeaderThread() {
	runtime.LockOSThread()
	handOff := func() {
		_ = execSupervised("/bin/sh", []string{"sh", "-c", reportPIDAndStall})
		os.Exit(2)
	}
	if unix.Gettid() == os.Getpid() {
		go handOff()
		select {}
	}
	handOff()
}

func startAndReadPID(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	line, err := bufio.NewReader(out).ReadString('\n')
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	require.NoError(t, err)
	require.Positive(t, pid)
	return pid
}

func waitForExit(t *testing.T, pid int) unix.WaitStatus {
	t.Helper()
	for {
		var status unix.WaitStatus
		_, err := unix.Wait4(pid, &status, 0, nil)
		if err == unix.EINTR {
			continue
		}
		require.NoError(t, err)
		return status
	}
}

// The options of a service can hide what the launcher must read.
func TestSeesLimits(t *testing.T) {
	const (
		meminfo = "self/root/proc/meminfo"
		limit   = "self/root/sys/fs/cgroup/system.slice/orders.service/memory.max"
	)
	pid := testRequest().PID
	for name, test := range map[string]struct {
		files  []string
		groups string
		want   bool
	}{
		"both":                 {files: []string{meminfo, limit}, want: true},
		"ProcSubset=pid":       {files: []string{limit}},
		"hidden cgroups":       {files: []string{meminfo}},
		"outside every cgroup": {files: []string{meminfo, "self/root/sys/fs/cgroup/memory.max"}, groups: "0::/\n"},
		"cgroup v1":            {files: []string{meminfo, limit}, groups: "4:memory:/\n0::/\n"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTarget(t)
			for _, file := range test.files {
				r.Write(file, "")
			}
			if test.groups != "" {
				r.WriteOf(pid, "cgroup", test.groups)
			}
			require.Equal(t, test.want, seesLimits(r.Dir, pid))
		})
	}
}

func TestVisible(t *testing.T) {
	dir := t.TempDir()
	file, secret := filepath.Join(dir, "file"), filepath.Join(dir, "secret")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	require.NoError(t, os.WriteFile(secret, nil, 0o000))

	assert.True(t, visible(os.Getpid(), file))
	assert.False(t, visible(os.Getpid(), filepath.Join(dir, "missing")))
	assert.False(t, visible(os.Getpid(), dir))
	assert.False(t, visible(math.MaxInt32, file), "the target has exited")
	if os.Getuid() != 0 {
		assert.False(t, visible(os.Getpid(), secret))
	}
}
