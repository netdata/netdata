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

// Environment of the worker and of the Attach client that replaces it.
var workerEnv = []string{"LANG=C", "LC_ALL=C"}

func attach(ctx context.Context, req protocol.AttachRequest) protocol.AttachResult {
	if err := checkAdmission(ctx, req); err != nil {
		return result(protocol.Blocked, err.Error())
	}
	if err := checkBundle(); err != nil {
		return result(protocol.Blocked, err.Error())
	}
	if err := checkUnmarked(req); err != nil {
		return result(protocol.Unknown, err.Error())
	}
	return attachWithWorker(ctx, req)
}

func attachWithWorker(ctx context.Context, req protocol.AttachRequest) protocol.AttachResult {
	worker := exec.Command("/proc/self/exe", workerOperation)
	worker.Env = workerEnv
	worker.Dir = "/"
	credentials := &syscall.Credential{Uid: req.UID, Gid: req.GID, Groups: []uint32{}}
	input, err := worker.StdinPipe()
	if err != nil {
		return result(protocol.Blocked, "Cannot start worker")
	}
	defer input.Close()
	output, err := worker.StdoutPipe()
	if err != nil {
		return result(protocol.Blocked, "Cannot start worker")
	}
	defer output.Close()

	// The restrictions apply to this OS thread only. Stay on it until it has
	// forked the worker, which passes them on to all its threads and the JVM.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := restrictThread(); err != nil {
		return result(protocol.Blocked, err.Error())
	}

	outcome := result(protocol.Blocked, "Worker failed before attachment")
	err = supervise(ctx, worker, credentials, func() {
		defer input.Close()
		if json.NewEncoder(input).Encode(req) != nil {
			return
		}
		outcome = exchange(input, output, func(stage string) error {
			return grantStage(ctx, req, stage)
		})
	})
	if err != nil && outcome.Status == protocol.Attached {
		return result(protocol.Unknown, "Acknowledgement interrupted after load")
	}
	return outcome
}

func restrictThread() error {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var capabilities [2]unix.CapUserData
	if err := unix.Capget(&header, &capabilities[0]); err != nil {
		return errors.New("Cannot inspect attachment capabilities")
	}
	capabilities[0].Inheritable, capabilities[1].Inheritable = 0, 0
	if unix.Capset(&header, &capabilities[0]) != nil || unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != nil {
		return errors.New("Cannot restrict attachment privileges")
	}
	return nil
}

// grantStage creates the marker last, right before the load. Discovery can read
// it at any time, so it must never exist for a JVM that is then refused. An
// interruption after that point can only prevent a load, never repeat one.
func grantStage(ctx context.Context, req protocol.AttachRequest, stage string) error {
	if err := checkBundle(); err != nil {
		return err
	}
	if err := checkAdmission(ctx, req); err != nil || stage != loadStage {
		return err
	}
	if err := checkUnmarked(req); err != nil {
		return err
	}
	return createMarker(markersDir, req.PID, req.StartTime)
}

func checkAdmission(ctx context.Context, req protocol.AttachRequest) error {
	if err := checkTarget(req); err != nil {
		return err
	}
	if !hasHeadroom(procfs.Root, cgroupfsRoot, req.PID) {
		return errors.New("Insufficient or unknown host or cgroup memory headroom")
	}
	if withdrawn(ctx) {
		return errors.New("Activation cancelled")
	}
	return nil
}

func checkTarget(req protocol.AttachRequest) error {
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

// withdrawn also checks the request pipe synchronously, because the goroutine
// watching it may not have been scheduled yet following a caller crash.
func withdrawn(ctx context.Context) bool {
	stdin := []unix.PollFd{{Fd: 0, Events: unix.POLLIN}}
	n, err := unix.Poll(stdin, 0)
	return n != 0 || err != nil || ctx.Err() != nil
}
