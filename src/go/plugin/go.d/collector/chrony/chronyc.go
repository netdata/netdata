// SPDX-License-Identifier: GPL-3.0-or-later

package chrony

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// chronycRunner runs the chronyc commands that chronyd answers only on its Unix socket.
type chronycRunner interface {
	serverStats() ([]byte, error)
}

func newNdsudoChronyc(timeout time.Duration, log *logger.Logger) *ndsudoChronyc {
	return &ndsudoChronyc{
		Logger:  log,
		timeout: timeout,
	}
}

// ndsudoChronyc runs chronyc through ndsudo, because the Unix socket of chronyd is open only to root and its own user.
type ndsudoChronyc struct {
	*logger.Logger

	timeout time.Duration
}

func (e *ndsudoChronyc) serverStats() ([]byte, error) {
	return ndexec.RunNDSudo(e.Logger, e.timeout, "chronyc-serverstats")
}
