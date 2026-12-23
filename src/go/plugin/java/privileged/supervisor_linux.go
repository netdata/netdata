// SPDX-License-Identifier: GPL-3.0-or-later

package privileged

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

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
	done := make(chan error, 1)
	// Keep the leader unreaped until its process group has been killed. Reaping first
	// permits PID/PGID reuse and could target an unrelated process group.
	go func() {
		var info unix.Siginfo
		var err error
		for {
			err = unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if err != unix.EINTR {
				break
			}
		}
		done <- err
	}()
	finished := make(chan error, 1)
	go func() {
		var cause error
		select {
		case cause = <-done:
		case <-ctx.Done():
			cause = ctx.Err()
			_ = killGroup(cmd)
			<-done
		}
		_ = killGroup(cmd)
		finished <- cause
	}()
	if exchange != nil {
		exchange()
	}
	cause := <-finished
	err := cmd.Wait()
	for {
		var status unix.WaitStatus
		_, reapErr := unix.Wait4(-cmd.Process.Pid, &status, 0, nil)
		if reapErr == unix.EINTR {
			continue
		}
		if reapErr != nil {
			break
		}
	}
	if cause != nil {
		return cause
	}
	return err
}

// netdata.service permits SETUID but does not require CAP_KILL. Signal the
// dropped-UID group as that UID, while the supervisor retains real/saved root.
func killGroup(cmd *exec.Cmd) error {
	if cmd.SysProcAttr.Credential == nil || os.Geteuid() != 0 {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	runtime.LockOSThread()
	uid := uintptr(cmd.SysProcAttr.Credential.Uid)
	_, _, err := syscall.RawSyscall(syscall.SYS_SETRESUID, ^uintptr(0), uid, ^uintptr(0))
	if err != 0 {
		runtime.UnlockOSThread()
		return err
	}
	killErr := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_, _, err = syscall.RawSyscall(syscall.SYS_SETRESUID, ^uintptr(0), 0, ^uintptr(0))
	if err != 0 {
		// Continuing on a thread with unexpected credentials is unsafe.
		os.Exit(1)
	}
	runtime.UnlockOSThread()
	return killErr
}
