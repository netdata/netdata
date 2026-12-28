// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// zpoolCLI returns the output of the zpool commands the collector runs.
type zpoolCLI interface {
	// listPools runs `zpool list -p`.
	listPools(ctx context.Context) ([]byte, error)
	// listVdevs runs `zpool list -p -v -L <pool>`. It takes one pool because the table of several pools is
	// ambiguous: a pool may have the name of a vdev class, such as cache, and both rows have no indentation.
	listVdevs(ctx context.Context, pool string) ([]byte, error)
}

// unprivilegedZpool runs zpool as the netdata user, without extra privileges.
type unprivilegedZpool struct {
	*logger.Logger

	binPath string
	timeout time.Duration
}

func (z *unprivilegedZpool) listPools(ctx context.Context) ([]byte, error) {
	return z.run(ctx, "list", "-p")
}

func (z *unprivilegedZpool) listVdevs(ctx context.Context, pool string) ([]byte, error) {
	return z.run(ctx, "list", "-p", "-v", "-L", pool)
}

func (z *unprivilegedZpool) run(ctx context.Context, args ...string) ([]byte, error) {
	out, _, _, err := ndexec.RunUnprivilegedWithOptionsUsageContext(
		ctx,
		z.Logger,
		z.timeout,
		ndexec.RunOptions{},
		z.binPath,
		args...)
	return out, err
}
