// SPDX-License-Identifier: GPL-3.0-or-later

package filelock

import (
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestLockerReleasesFileAfterUnlockError(t *testing.T) {
	const childDir = "NETDATA_TEST_FILELOCK_RELEASE_DIR"
	dir := os.Getenv(childDir)
	if dir == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLockerReleasesFileAfterUnlockError$", "-test.v")
		cmd.Env = append(os.Environ(), childDir+"="+t.TempDir())
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		if strings.Contains(string(out), "seccomp filter unavailable:") {
			t.Skipf("%s", out)
		}
		t.Logf("%s", out)
		return
	}

	l := New(dir)
	locked, err := l.Lock("owner")
	require.NoError(t, err)
	require.True(t, locked)
	// The filter is irreversible. It applies only to the OS thread in this
	// child, so do not return that thread to the scheduler.
	runtime.LockOSThread()
	if err := failFlockUnlock(); err != nil {
		if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENOSYS) {
			t.Skipf("seccomp filter unavailable: %v", err)
		}
		t.Fatal(err)
	}

	require.ErrorIs(t, l.Unlock("owner"), unix.EIO)
	locked, err = New(dir).Lock("owner")
	require.NoError(t, err)
	require.True(t, locked, "the next owner must be able to acquire the existing lock file")
}

func failFlockUnlock() error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	// seccomp_data.args starts at byte 16. The second 64-bit argument is
	// the flock operation. Load its low word in the host byte order.
	opOffset := uint32(24)
	if binary.NativeEndian.Uint32([]byte{1, 0, 0, 0}) != 1 {
		opOffset += 4
	}
	program := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 3, K: unix.SYS_FLOCK},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: opOffset},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 1, K: unix.LOCK_UN},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EIO)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	filter := unix.SockFprog{Len: uint16(len(program)), Filter: &program[0]}
	_, _, errno := unix.Syscall6(unix.SYS_PRCTL, unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER,
		uintptr(unsafe.Pointer(&filter)), 0, 0, 0)
	runtime.KeepAlive(program)
	if errno != 0 {
		return errno
	}
	return nil
}
