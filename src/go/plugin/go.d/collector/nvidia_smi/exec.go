// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

import (
	"context"
	"runtime"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// smiExec runs nvidia-smi and returns its XML output, one <nvidia_smi_log> document per query.
type smiExec interface {
	// start prepares the first query. Check calls it before any query.
	start(context.Context) error
	query(context.Context) ([]byte, error)
	stop()
}

func newSMIExec(path string, cfg Config, log *logger.Logger) (smiExec, error) {
	if cfg.LoopMode {
		return newLoopExec(path, cfg, log)
	}
	return &oneShotExec{
		Logger:  log,
		path:    path,
		timeout: cfg.Timeout.Duration(),
	}, nil
}

// oneShotExec runs nvidia-smi once per query.
type oneShotExec struct {
	*logger.Logger

	path    string
	timeout time.Duration
}

func (e *oneShotExec) start(context.Context) error { return nil }

func (e *oneShotExec) query(ctx context.Context) ([]byte, error) {
	run := ndexec.RunUnprivilegedWithOptionsUsageContext
	if runtime.GOOS == "windows" {
		run = ndexec.RunDirectWithOptionsUsageContext
	}
	out, _, _, err := run(ctx, e.Logger, e.timeout, ndexec.RunOptions{}, e.path, "-q", "-x")
	return out, err
}

func (e *oneShotExec) stop() {}
