// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ap

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

type iwBinary interface {
	devices(ctx context.Context) ([]byte, error)
	stationStatistics(ctx context.Context, ifaceName string) ([]byte, error)
}

func newIwExec(binPath string, timeout time.Duration) *iwCliExec {
	return &iwCliExec{
		binPath: binPath,
		timeout: timeout,
	}
}

type iwCliExec struct {
	*logger.Logger

	binPath string
	timeout time.Duration
}

func (e *iwCliExec) devices(ctx context.Context) ([]byte, error) {
	return e.run(ctx, "dev")
}

func (e *iwCliExec) stationStatistics(ctx context.Context, ifaceName string) ([]byte, error) {
	return e.run(ctx, ifaceName, "station", "dump")
}

func (e *iwCliExec) run(ctx context.Context, args ...string) ([]byte, error) {
	out, _, _, err := ndexec.RunUnprivilegedWithOptionsUsageContext(
		ctx,
		e.Logger,
		e.timeout,
		ndexec.RunOptions{},
		e.binPath,
		args...)
	return out, err
}
