// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// dmsetupCLI returns the output of `dmsetup status --target cache --noflush`.
type dmsetupCLI interface {
	cacheStatus() ([]byte, error)
}

// ndsudoDmsetup runs dmsetup through ndsudo: only root can read the status of device-mapper devices.
type ndsudoDmsetup struct {
	*logger.Logger

	timeout time.Duration
}

func (d *ndsudoDmsetup) cacheStatus() ([]byte, error) {
	return ndexec.RunNDSudo(d.Logger, d.timeout, "dmsetup-status-cache")
}
