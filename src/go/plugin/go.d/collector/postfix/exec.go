// SPDX-License-Identifier: GPL-3.0-or-later

package postfix

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

type postqueueBinary interface {
	list(context.Context) ([]byte, error)
}

func newPostqueueExec(binPath string, timeout time.Duration) *postqueueExec {
	return &postqueueExec{
		binPath: binPath,
		timeout: timeout,
	}
}

type postqueueExec struct {
	*logger.Logger

	binPath string
	timeout time.Duration
}

func (p *postqueueExec) list(ctx context.Context) ([]byte, error) {
	out, _, _, err := ndexec.RunUnprivilegedWithOptionsUsageContext(
		ctx, p.Logger, p.timeout, ndexec.RunOptions{}, p.binPath, "-p",
	)
	return out, err
}
