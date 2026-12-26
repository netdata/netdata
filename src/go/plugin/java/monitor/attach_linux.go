// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"runtime"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"golang.org/x/sys/unix"
)

func attach(ctx context.Context, req protocol.AttachRequest) protocol.AttachResult {
	if err := allowed(ctx, req); err != nil {
		return result(protocol.Blocked, err.Error())
	}
	if err := checkBundle(); err != nil {
		return result(protocol.Blocked, err.Error())
	}
	if err := checkAttempt(req); err != nil {
		return result(protocol.Unknown, err.Error())
	}
	cmd := exec.Command("/proc/self/exe", "worker")
	cmd.Env = []string{"LANG=C", "LC_ALL=C"}
	cmd.Dir = "/"
	credentials := &syscall.Credential{Uid: req.UID, Gid: req.GID, Groups: []uint32{}}
	input, err := cmd.StdinPipe()
	if err != nil {
		return result(protocol.Blocked, "Cannot start worker")
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		return result(protocol.Blocked, "Cannot start worker")
	}
	defer output.Close()
	// The fork/exec thread passes no_new_privs to every worker thread and the JVM.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var capabilities [2]unix.CapUserData
	if err := unix.Capget(&header, &capabilities[0]); err != nil {
		return result(protocol.Blocked, "Cannot inspect attachment capabilities")
	}
	capabilities[0].Inheritable, capabilities[1].Inheritable = 0, 0
	if unix.Capset(&header, &capabilities[0]) != nil || unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != nil {
		return result(protocol.Blocked, "Cannot restrict attachment privileges")
	}
	r := result(protocol.Blocked, "Worker failed before attachment")
	err = supervise(ctx, cmd, credentials, func() {
		defer input.Close()
		if json.NewEncoder(input).Encode(req) != nil {
			return
		}
		r = exchange(input, output, func(load bool) error {
			if err := checkBundle(); err != nil {
				return err
			}
			if load {
				if err := recordAttempt(req); err != nil {
					return err
				}
			}
			return allowed(ctx, req)
		})
	})
	if err != nil && r.Status == protocol.Attached {
		return result(protocol.Unknown, "Acknowledgement interrupted after load")
	}
	return r
}

func current(req protocol.AttachRequest) error {
	boot, err := procfs.BootID(procfs.Root)
	if err != nil || boot != req.BootID {
		return errors.New("Host boot identity changed")
	}
	p, err := inspect(procfs.Root, req.PID, boot)
	if err != nil || p == nil || !p.Eligible || p.StartTime != req.StartTime ||
		p.UID != req.UID || p.GID != req.GID || p.Application != req.Application {
		return errors.New("Process identity or eligibility changed")
	}
	return nil
}

func allowed(ctx context.Context, req protocol.AttachRequest) error {
	if err := current(req); err != nil {
		return err
	}
	if !headroom(procfs.Root, "/sys/fs/cgroup", req.PID) {
		return errors.New("Insufficient or unknown host or cgroup memory headroom")
	}
	// Also check the pipe synchronously, including when the EOF watcher has
	// not yet been scheduled following a parent crash.
	fds := []unix.PollFd{{Fd: 0, Events: unix.POLLIN}}
	n, err := unix.Poll(fds, 0)
	if n != 0 || err != nil || ctx.Err() != nil {
		return errors.New("Activation cancelled")
	}
	return nil
}
