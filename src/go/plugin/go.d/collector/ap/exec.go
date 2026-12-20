// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ap

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// iwCLI returns the output of the iw commands the collector runs.
type iwCLI interface {
	// listInterfaces runs `iw dev`.
	listInterfaces(ctx context.Context) ([]byte, error)
	// stationDump runs `iw <iface> station dump`.
	stationDump(ctx context.Context, iface string) ([]byte, error)
}

// unprivilegedIW runs iw as the netdata user, without extra privileges.
type unprivilegedIW struct {
	*logger.Logger

	binPath string
	timeout time.Duration
}

func (iw *unprivilegedIW) listInterfaces(ctx context.Context) ([]byte, error) {
	return iw.run(ctx, "dev")
}

func (iw *unprivilegedIW) stationDump(ctx context.Context, iface string) ([]byte, error) {
	return iw.run(ctx, iface, "station", "dump")
}

func (iw *unprivilegedIW) run(ctx context.Context, args ...string) ([]byte, error) {
	out, _, _, err := ndexec.RunUnprivilegedWithOptionsUsageContext(
		ctx,
		iw.Logger,
		iw.timeout,
		ndexec.RunOptions{},
		iw.binPath,
		args...)
	return out, err
}
