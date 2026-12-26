// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"context"
	"encoding/json"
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

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestDiscoveryWithdrawnByPipeClosure(t *testing.T) {
	proc, history := t.TempDir(), t.TempDir()
	boot := filepath.Join(proc, "sys/kernel/random")
	require.NoError(t, os.MkdirAll(boot, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(boot, "boot_id"), []byte("11111111-1111-1111-1111-111111111111\n"), 0600))
	marker := filepath.Join(history, "42-100")
	require.NoError(t, os.WriteFile(marker, nil, 0600))
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go cancelOnEOF(bufio.NewReader(r), cancel)
	require.NoError(t, w.Close())
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("closed pipe did not withdraw discovery")
	}
	_, err = discover(ctx, proc, history)
	require.ErrorIs(t, err, context.Canceled)
	_, err = liveAttempts(ctx, proc, history, "boot")
	require.ErrorIs(t, err, context.Canceled)
	require.FileExists(t, marker, "withdrawn discovery must not retire markers")
}

func TestDiscoverNativeBoundary(t *testing.T) {
	root := t.TempDir()
	write := func(path, content string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(content), 0644))
	}
	link := func(path, target string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0755))
		require.NoError(t, os.Symlink(target, filepath.Join(root, path)))
	}
	write("uptime", "133.45 0.00\n")
	write("sys/kernel/random/boot_id", "11111111-1111-1111-1111-111111111111\n")
	write("42/stat", "42 (java) S "+strings.Repeat("0 ", 18)+"12345 0")
	write("42/status", "Uid: 1001 1001 1001 1001\nGid: 1002 1002 1002 1002\n")
	write("42/cmdline", "java\x00-jar\x00/private/orders.jar\x00--password=not-returned\x00")
	link("42/exe", "/usr/bin/java")
	for _, ns := range []string{"pid", "user", "net"} {
		write("self/ns/"+ns, "")
		link("42/ns/"+ns, filepath.Join(root, "self/ns", ns))
	}
	link("self/root", root)
	link("42/root", root)
	// Mount namespace alone is deliberately irrelevant (systemd PrivateTmp).
	write("self/ns/mnt", "")
	write("42/ns/mnt", "")
	history := t.TempDir()
	found, err := discover(t.Context(), root, history)
	require.NoError(t, err)
	require.Len(t, found.Processes, 1)
	p := found.Processes[0]
	require.True(t, p.Eligible)
	require.Equal(t, protocol.DiscoveryVersion, found.Version)
	require.False(t, p.PriorLoad)
	require.NoError(t, reserve(history, protocol.AttachRequest{PID: p.PID, StartTime: p.StartTime}))
	prior, err := discover(t.Context(), root, history)
	require.NoError(t, err)
	marked := p
	marked.PriorLoad = true
	require.Equal(t, []protocol.Process{marked}, prior.Processes)
	write("uptime", "133.44 0.00\n")
	young, err := inspect(root, 42, p.BootID)
	require.NoError(t, err)
	require.False(t, young.Eligible)
	require.Equal(t, "Waiting for JVM startup", young.Reason)
	write("uptime", "133.45 0.00\n")
	write("42/cmdline", "java\x00-jar\x00orders.jar\x00"+strings.Repeat("x", maxCommand))
	long, err := inspect(root, 42, p.BootID)
	require.NoError(t, err)
	require.False(t, long.Eligible)
	write("42/cmdline", "java\x00-jar\x00orders.jar\x00")
	require.Equal(t, "orders.jar", p.Application)
	require.Equal(t, "11111111-1111-1111-1111-111111111111-42:12345", p.Instance())
	for _, ns := range []string{"pid", "user", "net"} {
		require.NoError(t, os.Remove(filepath.Join(root, "42/ns", ns)))
		write("42/ns/"+ns, "")
		p, err := inspect(root, 42, p.BootID)
		require.NoError(t, err)
		require.False(t, p.Eligible)
		require.Contains(t, p.Reason, ns)
		require.NoError(t, os.Remove(filepath.Join(root, "42/ns", ns)))
		link("42/ns/"+ns, filepath.Join(root, "self/ns", ns))
	}
	require.NoError(t, os.Remove(filepath.Join(root, "42/root")))
	require.NoError(t, os.Mkdir(filepath.Join(root, "different-root"), 0755))
	link("42/root", filepath.Join(root, "different-root"))
	different, err := inspect(root, 42, p.BootID)
	require.NoError(t, err)
	require.False(t, different.Eligible)
	require.Contains(t, different.Reason, "root filesystem")
	require.NoError(t, os.Remove(filepath.Join(root, "42/root")))
	link("42/root", root)
	write("42/status", "Uid: 0 1001 0 1001\nGid: 1002 1002 1002 1002\n")
	mixed, err := inspect(root, 42, p.BootID)
	require.NoError(t, err)
	require.False(t, mixed.Eligible)
	require.EqualValues(t, 1001, mixed.UID)
	require.Contains(t, mixed.Reason, "Mixed process credentials")
	write("42/status", "Uid: 0 0 0 0\nGid: 0 0 0 0\n")
	p2, err := inspect(root, 42, p.BootID)
	require.NoError(t, err)
	require.False(t, p2.Eligible)
	require.Contains(t, p2.Reason, "Root-owned")
}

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

func TestWorkerExitsWithSupervisor(t *testing.T) {
	const stalled = "echo $$; exec /bin/sleep 4"
	switch stage := os.Getenv("NETDATA_JAVA_SUPERVISOR_PROBE"); stage {
	case "worker":
		// Force the same handoff as a worker scheduled off the leader thread.
		runtime.LockOSThread()
		execProbe := func() {
			_ = execWorker("/bin/sh", []string{"sh", "-c", stalled})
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
		if err := workerPrivileges(); err != nil {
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

func TestAttachInputDeadline(t *testing.T) {
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer reader.Close()
	defer writer.Close()
	var req protocol.AttachRequest
	started := time.Now()
	require.Error(t, decodeWithTimeout(bufio.NewReaderSize(reader, maxRequest), &req, 50*time.Millisecond))
	require.Less(t, time.Since(started), time.Second)
}

func TestAttemptLifetime(t *testing.T) {
	req := testRequest(t)
	for name, tt := range map[string]struct {
		stat   string
		retire bool
	}{
		"partial":  {"broken", false},
		"same":     {"42 (java) S " + strings.Repeat("0 ", 18) + "1 0", false},
		"replaced": {"42 (java) S " + strings.Repeat("0 ", 18) + "2 0", true},
		"zombie":   {"42 (java) Z " + strings.Repeat("0 ", 18) + "1 0", true},
		"gone":     {"", true},
	} {
		t.Run(name, func(t *testing.T) {
			proc, dir := t.TempDir(), t.TempDir()
			require.NoError(t, reserve(dir, req))
			require.Error(t, reserve(dir, req))
			if tt.stat != "" {
				require.NoError(t, os.Mkdir(filepath.Join(proc, "42"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(proc, "42/stat"), []byte(tt.stat), 0600))
			}
			live, err := liveAttempts(t.Context(), proc, dir, req.BootID)
			require.NoError(t, err)
			require.Equal(t, !tt.retire, live[req.PID].PriorLoad)
			require.Equal(t, tt.retire, reserve(dir, req) == nil)
		})
	}
}

func TestHeadroom(t *testing.T) {
	proc, cgroups := t.TempDir(), t.TempDir()
	write := func(root, path, data string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(data), 0600))
	}
	write(proc, "42/cgroup", "0::/slice/app\n")
	write(proc, "meminfo", "MemAvailable: 98304 kB\n")
	write(cgroups, "slice/app/memory.max", "max\n")
	require.False(t, headroom(proc, cgroups, 42))
	write(cgroups, "slice/memory.max", "100663297\n")
	write(cgroups, "slice/memory.current", "1\n")
	require.True(t, headroom(proc, cgroups, 42))
	write(cgroups, "slice/memory.current", "2\n")
	require.False(t, headroom(proc, cgroups, 42))
	write(cgroups, "slice/memory.max", "max\n")
	require.True(t, headroom(proc, cgroups, 42))
	write(proc, "meminfo", "MemAvailable: 98303 kB\n")
	require.False(t, headroom(proc, cgroups, 42))
}

func TestPrivateFiles(t *testing.T) {
	req := testRequest(t)
	data := properties(req, "otel.traces.exporter=none", "/proc/42/fd/8")
	require.Contains(t, data, "otel.exporter.otlp.metrics.endpoint=https://127.0.0.1:19997/v1/metrics\n")
	require.Contains(t, data, "otel.exporter.otlp.metrics.headers=x-netdata-java-token="+req.Token+"\n")
	require.Contains(t, data, "otel.exporter.otlp.metrics.certificate=/proc/42/fd/8\n")
	require.Contains(t, data, "otel.resource.attributes=service.instance.id="+req.BootID+"-42:1\n")
	path, err := privateFile(data)
	require.NoError(t, err)
	descriptor, err := strconv.Atoi(filepath.Base(path))
	require.NoError(t, err)
	defer unix.Close(descriptor)
	require.True(t, visible(os.Getpid(), path))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0400), info.Mode().Perm())
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, string(got))
	_, err = unix.Write(descriptor, []byte("change"))
	require.ErrorIs(t, err, unix.EPERM)
}

func TestDiscoveryResponseBudget(t *testing.T) {
	// All target-controlled display values use the ASCII identifier alphabet.
	// Include a long refusal reason and the maximum integer widths.
	p := protocol.Process{
		PID:         math.MaxInt,
		StartTime:   math.MaxUint64,
		BootID:      strings.Repeat("a", 36),
		UID:         math.MaxUint32,
		GID:         math.MaxUint32,
		Application: strings.Repeat("a", 128),
		Location:    "Unsupported namespace/root filesystem",
		Reason:      strings.Repeat("a", 64),
		PriorLoad:   true,
	}
	out := protocol.Discovery{Version: protocol.DiscoveryVersion}
	for range protocol.MaxProcesses {
		out.Processes = append(out.Processes, p)
	}
	body, err := json.Marshal(out)
	require.NoError(t, err)
	require.Less(t, len(body), protocol.MaxResponseSize)
}
