// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"cmp"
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

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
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

// Only root can create a marker, so the agent in the process is the one of Netdata.
func TestQuestionAboutTheNextStart(t *testing.T) {
	dir, id := t.TempDir(), testRequest().ID()
	require.Equal(t, askStart, startQuestion(filepath.Join(dir, "missing"), id))
	require.Equal(t, askStart, startQuestion(dir, id))
	require.NoError(t, marker.Create(dir, id))
	require.Equal(t, askRestart, startQuestion(dir, id))
	id.StartTime++
	require.Equal(t, askStart, startQuestion(dir, id))

	client, err := os.ReadFile("../../../../collectors/java.plugin/NetdataAttach.java")
	require.NoError(t, err)
	for _, question := range []string{askStart, askRestart, askLoad} {
		require.Regexp(t, `(?m)^        `+question+`,?$`, string(client), "the Java client knows it")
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
	for name, test := range map[string]struct {
		file  string
		group string
		want  bool
	}{
		"limit":                {file: "system.slice/orders.service/memory.max", want: true},
		"no memory accounting": {file: "system.slice/orders.service/cgroup.controllers", want: true},
		"hidden cgroups":       {file: "cgroup.controllers"},
		"outside every cgroup": {file: "memory.max", group: "/"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTarget(t)
			r.Write("self/root/sys/fs/cgroup/"+test.file, "")
			group := cmp.Or(test.group, "/system.slice/orders.service")
			require.Equal(t, test.want, seesLimits(r.Dir, testRequest().PID, group))
		})
	}
}

func TestHiddenFrom(t *testing.T) {
	stock := buildinfo.StockDataDir
	t.Cleanup(func() { buildinfo.StockDataDir = stock })
	buildinfo.StockDataDir = t.TempDir()
	require.NoError(t, os.Mkdir(bundleDir(), 0o755))
	files := []string{startFile, launcherJar, agentJar, agentExtension, agentProperties}
	for _, name := range files {
		require.NoError(t, os.WriteFile(bundlePath(name), nil, 0o644))
	}

	r, pid := newTarget(t), testRequest().PID
	require.Equal(t, protocol.RefusedHidden, hiddenFrom(r.Dir, pid))
	require.Equal(t, protocol.RefusedHidden, hiddenFromLoad(r.Dir, pid))
	mounted := filepath.Join(r.Dir, "self/root", bundleDir())
	require.NoError(t, os.MkdirAll(filepath.Dir(mounted), 0o755))
	require.NoError(t, os.Symlink(bundleDir(), mounted))
	require.Equal(t, protocol.RefusedMeminfo, hiddenFrom(r.Dir, pid))
	require.Empty(t, hiddenFromLoad(r.Dir, pid), "the application need not see the memory")
	r.Write("self/root/proc/meminfo", "")
	require.Equal(t, protocol.RefusedLimits, hiddenFrom(r.Dir, pid))
	r.Write("self/root/sys/fs/cgroup/system.slice/orders.service/memory.max", "")
	require.Empty(t, hiddenFrom(r.Dir, pid))
	r.WriteOf(pid, "cgroup", "4:memory:/orders\n0::/system.slice/orders.service\n")
	require.Equal(t, protocol.RefusedCgroups, hiddenFrom(r.Dir, pid))
	require.Equal(t, protocol.RefusedCgroups, hiddenFromLoad(r.Dir, pid))
	r.WriteOf(pid, "cgroup", "0::/system.slice/orders.service\n")
	for _, name := range files {
		require.NoError(t, os.Rename(bundlePath(name), bundlePath("hidden")))
		require.Equal(t, protocol.RefusedHidden, hiddenFrom(r.Dir, pid), name)
		if name != startFile && name != launcherJar {
			require.Equal(t, protocol.RefusedHidden, hiddenFromLoad(r.Dir, pid), name)
		}
		require.NoError(t, os.Rename(bundlePath("hidden"), bundlePath(name)))
	}
}

func TestVisible(t *testing.T) {
	dir := t.TempDir()
	file, secret := filepath.Join(dir, "file"), filepath.Join(dir, "secret")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	require.NoError(t, os.WriteFile(secret, nil, 0o000))

	assert.True(t, visible(procfs.Root, os.Getpid(), file))
	assert.False(t, visible(procfs.Root, os.Getpid(), filepath.Join(dir, "missing")))
	assert.False(t, visible(procfs.Root, os.Getpid(), dir))
	assert.False(t, visible(procfs.Root, math.MaxInt32, file), "the target has exited")
	if os.Getuid() != 0 {
		assert.False(t, visible(procfs.Root, os.Getpid(), secret))
	}
}
