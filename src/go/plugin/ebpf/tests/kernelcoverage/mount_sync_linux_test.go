// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/syscalls"
)

const syscallWorkload = "NETDATA_EBPF_TEST_SYSCALL_WORKLOAD"

func TestMountSync(t *testing.T) {
	mode := os.Getenv("NETDATA_EBPF_TEST_MOUNT_SYNC")
	if mode != "1" && mode != "no-fexit" {
		t.Skip("requires a quiet, privileged disposable development VM")
	}

	t.Run("mount", func(t *testing.T) {
		reader, err := syscalls.OpenMount()
		if mode == "no-fexit" {
			require.ErrorContains(t, err, "requires fexit")
			require.Nil(t, reader)
			return
		}
		require.NoError(t, err)
		defer reader.Close()
		checkSyscallWorkload(t, reader, "mount", syscalls.Snapshot{
			// The worker also makes its namespace recursively private.
			"mount": {
				Calls:  3,
				Errors: 1,
			},
			"umount": {
				Calls:  2,
				Errors: 1,
			},
		})
	})
	for name, test := range map[string]struct {
		selected []string
		want     syscalls.Snapshot
	}{
		"all-sync": {
			selected: syscalls.SyncNames(),
			want: syscalls.Snapshot{
				"sync":            {Calls: 1},
				"syncfs":          {Calls: 1},
				"msync":           {Calls: 1},
				"fsync":           {Calls: 1},
				"fdatasync":       {Calls: 1},
				"sync_file_range": {Calls: 1},
			},
		},
		"sync-only": {
			selected: []string{"sync"},
			want:     syscalls.Snapshot{"sync": {Calls: 1}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			reader, err := syscalls.OpenSync(test.selected)
			require.NoError(t, err)
			defer reader.Close()
			checkSyscallWorkload(t, reader, "sync", test.want)
		})
	}
}

func checkSyscallWorkload(t *testing.T, reader syscalls.Reader, workload string, want syscalls.Snapshot) {
	t.Helper()
	before, err := reader.Read()
	require.NoError(t, err)
	runSyscallWorkload(t, workload)
	after, err := reader.Read()
	require.NoError(t, err)

	delta := make(syscalls.Snapshot, len(after))
	for name, current := range after {
		previous, found := before[name]
		require.True(t, found, "%s missing before workload", name)
		require.GreaterOrEqual(t, current.Calls, previous.Calls, "%s calls decreased", name)
		require.GreaterOrEqual(t, current.Errors, previous.Errors, "%s errors decreased", name)
		delta[name] = syscalls.Counts{
			Calls:  current.Calls - previous.Calls,
			Errors: current.Errors - previous.Errors,
		}
	}
	require.Len(t, before, len(delta), "syscall keys changed")
	require.Equal(t, want, delta)
	t.Logf("host deltas: %+v", delta)
}

func runSyscallWorkload(t *testing.T, workload string) {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestSyscallWorkload$")
	if workload == "mount" {
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNS}
		workload = "mount-child"
	}
	cmd.Env = append(os.Environ(), syscallWorkload+"="+workload)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}

// TestSyscallWorkload also runs against an installed Agent without opening another reader.
func TestSyscallWorkload(t *testing.T) {
	switch os.Getenv(syscallWorkload) {
	case "mount":
		runSyscallWorkload(t, "mount")
	case "mount-child":
		exerciseMountSyscalls(t)
	case "sync":
		exerciseSyncSyscalls(t)
	default:
		t.Skip("requires explicitly selecting a workload in a disposable development VM")
	}
}

func exerciseMountSyscalls(t *testing.T) {
	parentNS, err := os.Stat(filepath.Join("/proc", strconv.Itoa(os.Getppid()), "ns/mnt"))
	require.NoError(t, err)
	workerNS, err := os.Stat("/proc/self/ns/mnt")
	require.NoError(t, err)
	require.False(t, os.SameFile(parentNS, workerNS), "mount worker must have a separate mount namespace")
	require.NoError(t, unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""))

	target := t.TempDir()
	require.ErrorIs(t, unix.Mount("tmpfs", filepath.Join(target, "absent"), "tmpfs", 0, ""), unix.ENOENT)
	require.NoError(t, unix.Mount("tmpfs", target, "tmpfs", 0, "size=1m"))
	require.NoError(t, unix.Unmount(target, 0))
	require.ErrorIs(t, unix.Unmount(target, 0), unix.EINVAL)
}

func exerciseSyncSyscalls(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "sync-data"))
	require.NoError(t, err)
	defer file.Close()

	size := os.Getpagesize()
	require.NoError(t, file.Truncate(int64(size)))
	fd := int(file.Fd())
	data, err := unix.Mmap(fd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	require.NoError(t, err)
	defer unix.Munmap(data)
	data[0] = 1

	require.NoError(t, unix.Msync(data, unix.MS_SYNC))
	require.NoError(t, unix.Fdatasync(fd))
	require.NoError(t, unix.Fsync(fd))
	require.NoError(t, unix.SyncFileRange(fd, 0, int64(size), unix.SYNC_FILE_RANGE_WRITE))
	require.NoError(t, unix.Syncfs(fd))
	unix.Sync()
}
