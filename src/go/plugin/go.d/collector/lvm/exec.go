// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// lvsCLI returns the JSON report of lvs with the columns of lvsColumns for every logical volume of the host.
type lvsCLI interface {
	report() ([]byte, error)
}

// ndsudoLVS runs lvs through ndsudo: only root can read the LVM metadata and the usage of thin pools.
type ndsudoLVS struct {
	*logger.Logger

	timeout time.Duration
}

func (l *ndsudoLVS) report() ([]byte, error) {
	return ndexec.RunNDSudo(l.Logger, l.timeout, "lvs-report-json", "--options", lvsColumns)
}
