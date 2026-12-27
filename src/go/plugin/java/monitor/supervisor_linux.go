// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// supervise runs cmd with the given credentials in a process group of its own.
// It returns after killing and reaping the whole group, once the leader exits
// or ctx ends. exchange, if set, talks to the running command.
func supervise(ctx context.Context, cmd *exec.Cmd, credentials *syscall.Credential, exchange func()) error {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return err
	}
	// The worker runs in a separate session. Keep its lifetime bounded even
	// if the supervisor dies before it can enforce the attachment deadline.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:     true,
		Pdeathsig:  syscall.SIGKILL,
		Credential: credentials,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	pgid := cmd.Process.Pid
	killed := make(chan error, 1)
	go func() { killed <- killAfterExit(ctx, pgid, credentials) }()
	if exchange != nil {
		exchange()
	}
	cause := <-killed
	err := cmd.Wait()
	reapGroup(pgid)
	if cause != nil {
		return cause
	}
	return err
}

// killAfterExit kills the process group once its leader exits or ctx ends. The
// leader stays unreaped meanwhile. Reaping it first permits PID/PGID reuse and
// could target an unrelated process group.
func killAfterExit(ctx context.Context, pgid int, credentials *syscall.Credential) error {
	exited := make(chan error, 1)
	go func() { exited <- waitWithoutReaping(pgid) }()
	var cause error
	select {
	case cause = <-exited:
	case <-ctx.Done():
		cause = ctx.Err()
		_ = killGroup(pgid, credentials)
		<-exited
	}
	_ = killGroup(pgid, credentials)
	return cause
}

func waitWithoutReaping(pid int) error {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return err
		}
	}
}

// reapGroup collects the descendants that the supervisor adopted as a subreaper.
func reapGroup(pgid int) {
	for {
		var status unix.WaitStatus
		_, err := unix.Wait4(-pgid, &status, 0, nil)
		if err != nil && err != unix.EINTR {
			return
		}
	}
}

// killGroup signals the group as the user it runs as. netdata.service permits
// SETUID but does not require CAP_KILL.
func killGroup(pgid int, credentials *syscall.Credential) error {
	if credentials == nil || os.Geteuid() != 0 {
		return syscall.Kill(-pgid, syscall.SIGKILL)
	}
	runtime.LockOSThread()
	if err := setThreadEffectiveUID(credentials.Uid); err != nil {
		runtime.UnlockOSThread()
		return err
	}
	killErr := syscall.Kill(-pgid, syscall.SIGKILL)
	if err := setThreadEffectiveUID(0); err != nil {
		// Continuing on a thread with unexpected credentials is unsafe.
		os.Exit(1)
	}
	runtime.UnlockOSThread()
	return killErr
}

// setThreadEffectiveUID leaves the real and saved IDs, and with them the way
// back to root. The syscall package would change every thread of the process.
func setThreadEffectiveUID(uid uint32) error {
	const unchanged = ^uintptr(0)
	if _, _, errno := syscall.RawSyscall(syscall.SYS_SETRESUID, unchanged, uintptr(uid), unchanged); errno != 0 {
		return errno
	}
	return nil
}
