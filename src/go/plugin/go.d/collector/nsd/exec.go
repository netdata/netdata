// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package nsd

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// nsdControlCLI returns the output of `nsd-control stats_noreset`, which leaves the counters as they are.
type nsdControlCLI interface {
	stats() ([]byte, error)
}

// ndsudoNSDControl runs nsd-control through ndsudo: by default, the netdata user cannot read its keys.
type ndsudoNSDControl struct {
	*logger.Logger

	timeout time.Duration
}

func (n *ndsudoNSDControl) stats() ([]byte, error) {
	return ndexec.RunNDSudo(n.Logger, n.timeout, "nsd-control-stats")
}
