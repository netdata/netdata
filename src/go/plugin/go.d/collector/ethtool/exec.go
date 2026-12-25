// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ethtool

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// ethtoolCLI returns the output of `ethtool -m <iface>`: the decoded EEPROM of the interface's transceiver module.
type ethtoolCLI interface {
	moduleEEPROM(iface string) ([]byte, error)
}

// ndsudoEthtool runs ethtool through ndsudo: reading a module EEPROM requires the CAP_NET_ADMIN capability.
type ndsudoEthtool struct {
	*logger.Logger

	timeout time.Duration
}

func (e *ndsudoEthtool) moduleEEPROM(iface string) ([]byte, error) {
	return ndexec.RunNDSudo(e.Logger, e.timeout, "ethtool-module-info", "--devname", iface)
}
