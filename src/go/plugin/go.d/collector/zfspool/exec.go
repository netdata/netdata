// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

type zpoolCli interface {
	list(ctx context.Context) ([]byte, error)
	listWithVdev(ctx context.Context, pool string) ([]byte, error)
}

func newZpoolCLIExec(binPath string, timeout time.Duration) *zpoolCLIExec {
	return &zpoolCLIExec{
		binPath: binPath,
		timeout: timeout,
	}
}

type zpoolCLIExec struct {
	*logger.Logger

	binPath string
	timeout time.Duration
}

func (e *zpoolCLIExec) list(ctx context.Context) ([]byte, error) {
	return e.run(ctx, "list", "-p")
}

func (e *zpoolCLIExec) listWithVdev(ctx context.Context, pool string) ([]byte, error) {
	return e.run(ctx, "list", "-p", "-v", "-L", pool)
}

func (e *zpoolCLIExec) run(ctx context.Context, args ...string) ([]byte, error) {
	out, _, _, err := ndexec.RunUnprivilegedWithOptionsUsageContext(
		ctx,
		e.Logger,
		e.timeout,
		ndexec.RunOptions{},
		e.binPath,
		args...)
	return out, err
}
