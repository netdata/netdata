// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package postfix

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// postqueueCLI returns the output of the postqueue command the collector runs.
type postqueueCLI interface {
	// listQueue runs `postqueue -p`.
	listQueue(ctx context.Context) ([]byte, error)
}

// unprivilegedPostqueue runs postqueue as the netdata user. By default, Postfix lets every user list the queue.
type unprivilegedPostqueue struct {
	*logger.Logger

	binPath string
	timeout time.Duration
}

func (p *unprivilegedPostqueue) listQueue(ctx context.Context) ([]byte, error) {
	out, _, _, err := ndexec.RunUnprivilegedWithOptionsUsageContext(
		ctx,
		p.Logger,
		p.timeout,
		ndexec.RunOptions{},
		p.binPath,
		"-p")
	return out, err
}
