// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/vfs"
)

func TestVFS(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_VFS") != "1" {
		t.Skip("requires a quiet, privileged disposable guest with a writable cgroup v2 hierarchy")
	}
	path := os.Getenv("NETDATA_EBPF_TEST_VFS_WORKER")
	require.NotEmpty(t, path, "compile testdata/vfs/workload.c and supply its path")
	wantNoFsync := os.Getenv("NETDATA_EBPF_TEST_VFS_NO_FSYNC") == "1"

	fixture := filepath.Join(t.TempDir(), "fixture")
	out, err := exec.CommandContext(t.Context(), path, "prepare", fixture).CombinedOutput()
	require.NoError(t, err, "%s", out)
	beforeGroup := makeVFSGroup(t)
	afterGroup := makeVFSGroup(t)
	worker := startVFSWorker(t, path, fixture)
	pid := uint32(worker.pid)
	beforeGroup.join(t, worker.pid)

	writer, err := unix.Open(filepath.Join(fixture, "blocked-fifo"), unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	defer unix.Close(writer)

	host, err := vfs.Open()
	require.NoError(t, err)
	defer host.Close()
	scoped, err := vfs.OpenScoped()
	require.NoError(t, err)
	defer scoped.Close()
	hostFsyncErr, scopedFsyncErr := host.FsyncError(), scoped.FsyncError()
	if wantNoFsync {
		require.Error(t, hostFsyncErr, "expected the host-only reader to report unavailable fsync coverage")
		require.Error(t, scopedFsyncErr, "expected the scoped reader to report unavailable fsync coverage")
		t.Logf("fsync unavailable in both modes: host-only: %v, scoped: %v", hostFsyncErr, scopedFsyncErr)
	} else {
		require.NoError(t, hostFsyncErr, "expected full fsync coverage in the host-only reader")
		require.NoError(t, scopedFsyncErr, "expected full fsync coverage in the scoped reader")
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var pidNS unix.Stat_t
	require.NoError(t, unix.Stat("/proc/thread-self/ns/pid", &pidNS))
	observer := process.ProcReader{PIDNamespace: uint32(pidNS.Ino), TID: uint32(unix.Gettid())}
	require.NoError(t, scoped.SetWitnessReader(observer))
	statPath := filepath.Join("/proc", strconv.Itoa(worker.pid), "stat")
	_, err = os.ReadFile(statPath)
	require.NoError(t, err)

	// Socket commands and acknowledgments do not enter the measured VFS methods.
	before := readVFSHostSnapshots(t, host, scoped)
	if wantNoFsync {
		for _, snapshot := range before {
			require.Zero(t, snapshot.Calls[vfs.Fsync], "fsync calls before the workload")
			require.Zero(t, snapshot.Errors[vfs.Fsync], "fsync errors before the workload")
		}
	}
	worker.send(t, 'a')
	worker.expect(t, 'd')
	after := readVFSHostSnapshots(t, host, scoped)
	want := vfs.Snapshot{
		Calls:      [vfs.OperationCount]uint64{vfs.Read: 6, vfs.Write: 5, vfs.OpenFile: 6, vfs.Create: 2, vfs.Unlink: 2, vfs.Fsync: 5},
		Errors:     [vfs.OperationCount]uint64{vfs.Read: 2, vfs.Write: 3, vfs.OpenFile: 1, vfs.Create: 1, vfs.Unlink: 1, vfs.Fsync: 2},
		ReadBytes:  35,
		WriteBytes: 31,
	}
	if wantNoFsync {
		want.Calls[vfs.Fsync] = 0
		want.Errors[vfs.Fsync] = 0
	}
	checkVFSHostDeltas(t, "file workload", before, after, want)

	group := beforeGroup.id
	wantEvents := []vfsCompletion{
		{process.VFSOpen, 0, group}, // path-only open
		{process.VFSOpen, 0, group},
		{process.VFSWrite, 13, group},
		{process.VFSWrite, 18, group},
		{process.VFSWrite, -int64(unix.EFBIG), group},
		{process.VFSFsync, 0, group},
		{process.VFSFsync, 0, group},
		{process.VFSOpen, 0, group},
		{process.VFSRead, 7, group},
		{process.VFSRead, 24, group},
		{process.VFSRead, 0, group},
		{process.VFSRead, 4, group},
		{process.VFSRead, -int64(unix.EBADF), group},
		{process.VFSRead, -int64(unix.EBADF), group},
		{process.VFSWrite, -int64(unix.EBADF), group},
		{process.VFSWrite, -int64(unix.EBADF), group},
		{process.VFSOpen, -int64(unix.ENXIO), group},
		{process.VFSOpen, 0, group},
		{process.VFSFsync, -int64(unix.EINVAL), group},
		{process.VFSFsync, -int64(unix.EINVAL), group},
		{process.VFSOpen, 0, group},
		{process.VFSFsync, 0, group},
		{process.VFSCreate, 0, group},
		{process.VFSCreate, -int64(unix.EACCES), group},
		{process.VFSUnlink, 0, group},
		{process.VFSUnlink, -int64(unix.EACCES), group},
	}
	events := drainVFS(t, scoped)
	if wantNoFsync {
		wantEvents = slices.DeleteFunc(wantEvents, func(event vfsCompletion) bool {
			return event.kind == process.VFSFsync
		})
		for _, event := range events {
			require.NotEqual(t, process.VFSFsync, event.Kind, "unexpected scoped sync completion")
		}
	}
	assert.Equal(t, wantEvents, workerVFSCompletions(events, pid), "file operation completions")

	worker.send(t, 'm')
	worker.waitForRead(t)
	pending := drainVFS(t, scoped)
	require.Empty(t, workerVFSCompletions(pending, pid), "the blocked read must not have a completion yet")
	events = append(events, pending...)
	afterGroup.join(t, worker.pid)
	pending = drainVFS(t, scoped)
	require.Empty(t, workerVFSCompletions(pending, pid), "moving the blocked worker must not complete its read")
	events = append(events, pending...)

	before = readVFSHostSnapshots(t, host, scoped)
	n, err := unix.Write(writer, []byte("abc"))
	require.NoError(t, err)
	require.Equal(t, 3, n)
	worker.expect(t, 'd')
	after = readVFSHostSnapshots(t, host, scoped)
	// The controller's FIFO write and the worker's read both enter the host counters.
	checkVFSHostDeltas(t, "FIFO release", before, after, vfs.Snapshot{
		Calls: [vfs.OperationCount]uint64{vfs.Read: 1, vfs.Write: 1}, ReadBytes: 3, WriteBytes: 3,
	})
	t.Logf("blocked FIFO read returned 3 bytes after PID %d moved from cgroup %d to %d",
		pid, beforeGroup.id, afterGroup.id)

	_, err = os.ReadFile(statPath)
	require.NoError(t, err)
	completed := drainVFS(t, scoped)
	require.Equal(t, []vfsCompletion{{process.VFSRead, 3, afterGroup.id}},
		workerVFSCompletions(completed, pid), "completion uses the worker's new cgroup")
	checkVFSWitnesses(t, append(events, completed...), observer, pid)
}

type vfsGroup struct {
	path string
	id   uint64
}

func makeVFSGroup(t *testing.T) vfsGroup {
	t.Helper()
	group, err := os.MkdirTemp("/sys/fs/cgroup", "netdata-vfs-")
	require.NoError(t, err, "use a writable cgroup v2 hierarchy")
	t.Cleanup(func() { require.NoError(t, os.Remove(group)) })
	var stat unix.Stat_t
	require.NoError(t, unix.Stat(group, &stat))
	return vfsGroup{group, stat.Ino}
}

func (g vfsGroup) join(t *testing.T, pid int) {
	t.Helper()
	members := filepath.Join(g.path, "cgroup.procs")
	require.NoError(t, os.WriteFile(members, []byte(strconv.Itoa(pid)), 0))
	data, err := os.ReadFile(members)
	require.NoError(t, err)
	require.Contains(t, strings.Fields(string(data)), strconv.Itoa(pid))
}

func readVFSHostSnapshots(t *testing.T, host, scoped vfs.Reader) [2]vfs.Snapshot {
	t.Helper()
	first, err := host.Read()
	require.NoError(t, err)
	second, err := scoped.Read()
	require.NoError(t, err)
	return [2]vfs.Snapshot{first, second}
}

func checkVFSHostDeltas(t *testing.T, phase string, before, after [2]vfs.Snapshot, want vfs.Snapshot) {
	t.Helper()
	for i, mode := range []string{"host-only", "scoped"} {
		got := vfs.Snapshot{
			ReadBytes:  after[i].ReadBytes - before[i].ReadBytes,
			WriteBytes: after[i].WriteBytes - before[i].WriteBytes,
		}
		for op := range got.Calls {
			got.Calls[op] = after[i].Calls[op] - before[i].Calls[op]
			got.Errors[op] = after[i].Errors[op] - before[i].Errors[op]
		}
		assert.Equal(t, want, got, "%s %s host delta on a quiet guest", phase, mode)
		t.Logf("%s %s host calls=%v errors=%v read_bytes=%d write_bytes=%d",
			phase, mode, got.Calls, got.Errors, got.ReadBytes, got.WriteBytes)
	}
}

type vfsCompletion struct {
	kind   process.EventKind
	result int64
	group  uint64
}

func drainVFS(t *testing.T, reader vfs.ScopedReader) []process.Event {
	t.Helper()
	batch, err := reader.Drain()
	require.NoError(t, err)
	require.Zero(t, batch.Loss, "scope loss")
	require.Zero(t, batch.WitnessLoss, "proc witness loss")
	require.GreaterOrEqual(t, batch.Consumed, batch.Produced, "unread records")
	return batch.Events
}

func workerVFSCompletions(events []process.Event, pid uint32) []vfsCompletion {
	var completions []vfsCompletion
	for _, event := range events {
		if event.Kind != process.ProcWitness && event.Process.TGID == pid {
			completions = append(completions, vfsCompletion{event.Kind, event.Result, event.CgroupID})
		}
	}
	return completions
}

func checkVFSWitnesses(t *testing.T, events []process.Event, observer process.ProcReader, pid uint32) {
	t.Helper()
	var witnesses []process.Event
	for _, event := range events {
		if event.Kind == process.ProcWitness && event.Reader == observer && event.SubjectPID == pid {
			witnesses = append(witnesses, event)
		}
	}
	require.Len(t, witnesses, 2, "worker proc stat observations")
	first, last := witnesses[0], witnesses[1]
	require.Equal(t, pid, first.Process.TGID)
	require.NotZero(t, first.Process.StartBootNS)
	require.Equal(t, first.Process, last.Process)
	require.Equal(t, first.ImageID, last.ImageID)
	for _, event := range events {
		if event.Kind != process.ProcWitness && event.Process.TGID == pid {
			require.Equal(t, first.Process, event.Process, "issuer identity")
			require.Equal(t, first.ImageID, event.ImageID, "issuer image")
			require.GreaterOrEqual(t, event.TimeNS, first.TimeNS, "completion before first witness")
			require.LessOrEqual(t, event.TimeNS, last.TimeNS, "completion after last witness")
		}
	}
}

type vfsWorker struct {
	pid     int
	control int
}

func startVFSWorker(t *testing.T, path, fixture string) vfsWorker {
	t.Helper()
	sockets, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	control, childFD := sockets[0], sockets[1]
	child := os.NewFile(uintptr(childFD), "vfs-control")
	defer child.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, path, "serve", fixture)
	cmd.ExtraFiles = []*os.File{child}
	cmd.Stderr = os.Stderr
	t.Cleanup(func() {
		_ = unix.Close(control)
		if cmd.Process != nil {
			if t.Failed() {
				cancel()
			}
			if err := cmd.Wait(); !t.Failed() {
				require.NoError(t, err)
			}
		}
	})
	require.NoError(t, unix.SetsockoptTimeval(control, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 8}))
	require.NoError(t, cmd.Start())
	worker := vfsWorker{pid: cmd.Process.Pid, control: control}
	worker.expect(t, 'r')
	return worker
}

func (w vfsWorker) send(t *testing.T, command byte) {
	t.Helper()
	n, err := unix.SendmsgN(w.control, []byte{command}, nil, nil, unix.MSG_NOSIGNAL)
	require.NoError(t, err)
	require.Equal(t, 1, n)
}

func (w vfsWorker) expect(t *testing.T, response byte) {
	t.Helper()
	var buffer [1]byte
	n, _, err := unix.Recvfrom(w.control, buffer[:], 0)
	require.NoError(t, err, "worker PID %d", w.pid)
	require.Equal(t, 1, n, "worker PID %d", w.pid)
	require.Equal(t, response, buffer[0], "worker PID %d", w.pid)
}

func (w vfsWorker) waitForRead(t *testing.T) {
	t.Helper()
	path := filepath.Join("/proc", strconv.Itoa(w.pid), "stack")
	var stack []byte
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		stack, err = os.ReadFile(path)
		require.NoError(t, err, "read the worker's kernel stack on a privileged guest")
		if bytes.Contains(stack, []byte("vfs_read+")) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("worker PID %d never blocked inside vfs_read: %s", w.pid, stack)
}
