// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package samba

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// smbstatusCLI returns the output of `smbstatus -P`: the counters that all smbd processes keep together.
type smbstatusCLI interface {
	profile() ([]byte, error)
}

// ndsudoSmbstatus runs smbstatus through ndsudo: smbstatus works only as root.
type ndsudoSmbstatus struct {
	*logger.Logger

	timeout time.Duration
}

func (e *ndsudoSmbstatus) profile() ([]byte, error) {
	return ndexec.RunNDSudo(e.Logger, e.timeout, "smbstatus-profile")
}
