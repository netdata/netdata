// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/vfs"
)

func TestVFSImageLifetime(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_VFS_LIFETIME") != "1" {
		t.Skip("requires a privileged disposable guest with native scoped VFS support")
	}
	fixture := os.Getenv("NETDATA_EBPF_TEST_VFS_LIFETIME_WORKER")
	require.NotEmpty(t, fixture, "compile testdata/vfs/lifetime.c with -pthread and supply its path")

	t.Run("leader exit leaves a live sibling", func(t *testing.T) {
		reader, err := vfs.OpenScoped()
		require.NoError(t, err)
		defer reader.Close()
		worker, reap := startVFSLifetimeWorker(t, fixture, "leader-exit")
		before := liveVFSImage(t, reader, worker.pid)

		worker.send(t, 'l')
		worker.expect(t, 'l')
		statPath := filepath.Join("/proc", strconv.Itoa(worker.pid), "stat")
		require.Eventually(t, func() bool {
			stat, err := os.ReadFile(statPath)
			end := bytes.LastIndexByte(stat, ')')
			return err == nil && end >= 0 && end+2 < len(stat) && stat[end+2] == 'Z'
		}, 5*time.Second, 10*time.Millisecond, "the process leader must be a zombie before its sibling writes")
		live := liveVFSImage(t, reader, worker.pid)
		require.Equal(t, before.Process, live.Process)
		require.Equal(t, before.ImageID, live.ImageID)
		require.Zero(t, live.TerminalNS)
		require.ErrorIs(t, reader.DeleteApp(live.Process, live.ImageID), syscall.EBUSY)

		worker.send(t, 'b')
		worker.expect(t, 'd')
		after := liveVFSImage(t, reader, worker.pid)
		requireVFSLifetimeTransfers(t, before, after, 5)
		worker.send(t, 'q')
		worker.expect(t, 'd')
		reap()
		final := waitVFSTerminalImage(t, reader, after)
		requireVFSLifetimeTransfers(t, before, final, 12)
		deleteVFSFinalImage(t, reader, final)
	})

	t.Run("nonleader exec retires only the preceding generation", func(t *testing.T) {
		reader, err := vfs.OpenScoped()
		require.NoError(t, err)
		defer reader.Close()
		worker, reap := startVFSLifetimeWorker(t, fixture, "sibling-exec")
		before := liveVFSImage(t, reader, worker.pid)

		worker.send(t, 'x')
		worker.expect(t, 'x')
		previous := waitVFSTerminalImage(t, reader, before)
		requireVFSLifetimeTransfers(t, before, previous, 3)
		deleteVFSFinalImage(t, reader, previous)
		current := liveVFSImage(t, reader, worker.pid)
		require.Equal(t, previous.Process, current.Process, "exec preserves TGID and group birth")
		require.NotEqual(t, previous.ImageID, current.ImageID)
		require.Zero(t, current.TerminalNS)
		require.ErrorIs(t, reader.DeleteApp(current.Process, current.ImageID), syscall.EBUSY)

		worker.send(t, 'b')
		worker.expect(t, 'd')
		worker.send(t, 'q')
		worker.expect(t, 'd')
		reap()
		final := waitVFSTerminalImage(t, reader, current)
		requireVFSLifetimeTransfers(t, current, final, 12)
		deleteVFSFinalImage(t, reader, final)
	})

	t.Run("removed cgroup keeps its final transfers until acknowledgment", func(t *testing.T) {
		path, err := os.MkdirTemp("/sys/fs/cgroup", "netdata-vfs-lifetime-")
		require.NoError(t, err, "use a writable cgroup v2 hierarchy")
		t.Cleanup(func() {
			if err := os.Remove(path); !os.IsNotExist(err) {
				require.NoError(t, err)
			}
		})
		var stat unix.Stat_t
		require.NoError(t, unix.Stat(path, &stat))
		group := vfsGroup{path: path, id: stat.Ino}
		reader, err := vfs.OpenScoped()
		require.NoError(t, err)
		defer reader.Close()
		worker, reap := startVFSLifetimeWorker(t, fixture, "cgroup")
		group.join(t, worker.pid)

		worker.send(t, 'b')
		worker.expect(t, 'd')
		live := readVFSLifetimeGroup(t, reader, group.id)
		require.True(t, live.CountsValid)
		require.Equal(t, lifetimeTransferSnapshot(5), live.Counts)
		require.Zero(t, live.TerminalNS)
		require.ErrorIs(t, reader.DeleteCgroup(group.id), syscall.EBUSY)

		worker.send(t, 'q')
		worker.expect(t, 'd')
		reap()
		empty := readVFSLifetimeGroup(t, reader, group.id)
		require.True(t, empty.CountsValid)
		require.Equal(t, lifetimeTransferSnapshot(12), empty.Counts)
		require.Zero(t, empty.TerminalNS)
		require.ErrorIs(t, reader.DeleteCgroup(group.id), syscall.EBUSY)
		require.NoError(t, os.Remove(path))

		var final vfs.CgroupCounter
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			rows, err := reader.ReadCgroups()
			if !assert.NoError(c, err) {
				return
			}
			for _, row := range rows {
				if row.ID == group.id {
					assert.True(c, row.CountsValid)
					assert.NotZero(c, row.TerminalNS)
					assert.Equal(c, empty.Counts, row.Counts)
					final = row
					return
				}
			}
			assert.Fail(c, "terminal cgroup missing", "cgroup ID %d", group.id)
		}, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, final, readVFSLifetimeGroup(t, reader, group.id), "terminal counts remain immutable")
		require.NoError(t, reader.DeleteCgroup(group.id))
		require.NoError(t, reader.DeleteCgroup(group.id), "repeated acknowledgment is harmless")
		rows, err := reader.ReadCgroups()
		require.NoError(t, err)
		for _, row := range rows {
			require.NotEqual(t, group.id, row.ID)
		}
	})
}

func lifetimeTransferSnapshot(count uint64) vfs.Snapshot {
	return vfs.Snapshot{
		Calls:     [vfs.OperationCount]uint64{vfs.Read: count, vfs.Write: count},
		ReadBytes: 8 * count, WriteBytes: 8 * count,
	}
}

func readVFSLifetimeGroup(t *testing.T, reader vfs.ScopedReader, id uint64) vfs.CgroupCounter {
	t.Helper()
	rows, err := reader.ReadCgroups()
	require.NoError(t, err)
	for _, row := range rows {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("cgroup %d has no counter row", id)
	return vfs.CgroupCounter{}
}

func startVFSLifetimeWorker(t *testing.T, path, mode string) (vfsWorker, func()) {
	t.Helper()
	sockets, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	control, childFD := sockets[0], sockets[1]
	t.Cleanup(func() { _ = unix.Close(control) })
	child := os.NewFile(uintptr(childFD), "image-control")
	defer child.Close()
	dataFD, err := unix.MemfdCreate("vfs-lifetime-data", unix.MFD_CLOEXEC)
	require.NoError(t, err)
	data := os.NewFile(uintptr(dataFD), "image-data")
	defer data.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, path, mode)
	cmd.ExtraFiles = []*os.File{child, data}
	cmd.Stderr = os.Stderr
	require.NoError(t, unix.SetsockoptTimeval(control, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 8}))
	require.NoError(t, cmd.Start())
	reaped := false
	t.Cleanup(func() {
		if !reaped {
			cancel()
			_ = cmd.Wait()
		}
	})
	worker := vfsWorker{pid: cmd.Process.Pid, control: control}
	worker.expect(t, 'r')
	return worker, func() {
		t.Helper()
		reaped = true
		require.NoError(t, cmd.Wait())
	}
}

func readVFSLifetimeImages(t *testing.T, reader vfs.ScopedReader, pid int) []vfs.AppCounter {
	t.Helper()
	rows, err := reader.ReadApps()
	require.NoError(t, err)
	var matching []vfs.AppCounter
	for _, row := range rows {
		if row.Process.TGID == uint32(pid) {
			require.True(t, row.CountsValid)
			matching = append(matching, row)
		}
	}
	return matching
}

// Starting the fixture can leave a terminal row for the forked child that
// executed it. At each handshake exactly one generation can still issue I/O.
func liveVFSImage(t *testing.T, reader vfs.ScopedReader, pid int) vfs.AppCounter {
	t.Helper()
	var live []vfs.AppCounter
	for _, row := range readVFSLifetimeImages(t, reader, pid) {
		if row.TerminalNS == 0 {
			live = append(live, row)
		}
	}
	require.Len(t, live, 1)
	return live[0]
}

func waitVFSTerminalImage(t *testing.T, reader vfs.ScopedReader, key vfs.AppCounter) vfs.AppCounter {
	t.Helper()
	var final vfs.AppCounter
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		rows, err := reader.ReadTerminalApps()
		if !assert.NoError(c, err) {
			return
		}
		for _, row := range rows {
			if row.Process == key.Process && row.ImageID == key.ImageID {
				assert.True(c, row.CountsValid)
				assert.NotZero(c, row.TerminalNS)
				assert.GreaterOrEqual(c, row.TerminalNS, row.LastNS)
				final = row
				return
			}
		}
		assert.Fail(c, "terminal image missing", "process %v generation %d", key.Process, key.ImageID)
	}, 5*time.Second, 10*time.Millisecond)
	return final
}

func requireVFSLifetimeTransfers(t *testing.T, before, after vfs.AppCounter, count uint64) {
	t.Helper()
	require.Equal(t, before.Process, after.Process)
	require.Equal(t, before.ImageID, after.ImageID)
	for _, operation := range []vfs.Operation{vfs.Read, vfs.Write} {
		require.Equal(t, before.Counts.Calls[operation]+count, after.Counts.Calls[operation], "calls for operation %d", operation)
		require.Equal(t, before.Counts.Errors[operation], after.Counts.Errors[operation], "errors for operation %d", operation)
	}
	require.Equal(t, before.Counts.ReadBytes+8*count, after.Counts.ReadBytes)
	require.Equal(t, before.Counts.WriteBytes+8*count, after.Counts.WriteBytes)
}

func deleteVFSFinalImage(t *testing.T, reader vfs.ScopedReader, final vfs.AppCounter) {
	t.Helper()
	require.NoError(t, reader.DeleteApp(final.Process, final.ImageID))
	require.NoError(t, reader.DeleteApp(final.Process, final.ImageID), "repeated acknowledgment is harmless")
	for _, row := range readVFSLifetimeImages(t, reader, int(final.Process.TGID)) {
		require.NotEqual(t, final.ImageID, row.ImageID)
	}
	rows, err := reader.ReadTerminalApps()
	require.NoError(t, err)
	for _, row := range rows {
		if row.Process == final.Process {
			require.NotEqual(t, final.ImageID, row.ImageID)
		}
	}
}
