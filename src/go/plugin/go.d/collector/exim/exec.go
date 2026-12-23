// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package exim

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// eximCLI returns the output of `exim -bpc`: the number of messages in the default queue, and nothing else.
type eximCLI interface {
	countQueuedEmails() ([]byte, error)
}

// ndsudoExim runs exim through ndsudo: by default, only Exim administrators, such as root, can count the queue.
type ndsudoExim struct {
	*logger.Logger

	timeout time.Duration
}

func (e *ndsudoExim) countQueuedEmails() ([]byte, error) {
	return ndexec.RunNDSudo(e.Logger, e.timeout, "exim-bpc")
}
