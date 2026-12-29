// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"context"
	"errors"
	"io"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"golang.org/x/sys/unix"
)

func attach(ctx context.Context, req protocol.Request) protocol.Result {
	if err := checkAdmission(ctx, req); err != nil {
		return result(protocol.Blocked, err.Error())
	}
	if err := checkBundle(); err != nil {
		return result(protocol.Blocked, err.Error())
	}
	if err := prepareHistory(procfs.Root, marker.Dir); err != nil {
		return result(protocol.Unknown, err.Error())
	}
	if err := checkUnloaded(procfs.Root, marker.Dir, req.ID()); err != nil {
		return result(protocol.Unknown, err.Error())
	}
	outcome := result(protocol.Blocked, "Worker failed before attachment"+tryAgain)
	err := superviseWorker(ctx, attachWorkerOperation, req, func(input io.Writer, output io.Reader) {
		outcome = exchange(input, output, func(stage string) error {
			return grantStage(ctx, req, stage)
		})
	})
	if err != nil && outcome.Status == protocol.Attached {
		return result(protocol.Unknown, "Acknowledgement interrupted after load"+noRetry)
	}
	return outcome
}

// grantStage creates the marker last, right before the load. java.plugin can read
// it at any time, so it must never exist for a JVM that is then refused. An
// interruption after that point can only prevent a load, never repeat one.
func grantStage(ctx context.Context, req protocol.Request, stage string) error {
	if err := checkBundle(); err != nil {
		return err
	}
	if err := checkAdmission(ctx, req); err != nil || stage != loadStage {
		return err
	}
	if err := checkUnloaded(procfs.Root, marker.Dir, req.ID()); err != nil {
		return err
	}
	if marker.Create(marker.Dir, req.ID()) != nil {
		return errors.New("Unable to reserve this JVM for loading" + tryAgain)
	}
	return nil
}

func checkAdmission(ctx context.Context, req protocol.Request) error {
	if err := checkAttachable(procfs.Root, req); err != nil {
		return err
	}
	if !hasHeadroom(procfs.Root, cgroupfsRoot, req.PID) {
		return errors.New("Insufficient or unknown host or cgroup memory headroom. " +
			"Free memory or raise the memory limit, then restart the job.")
	}
	if withdrawn(ctx) {
		return errors.New("Activation cancelled" + tryAgain)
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
