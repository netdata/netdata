// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package adaptecraid

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// arcconfCLI returns the arcconf reports on the devices of the first controller.
type arcconfCLI interface {
	logicalDevices() ([]byte, error)
	physicalDevices() ([]byte, error)
}

// ndsudoArcconfCLI runs arcconf as root through ndsudo, which holds the arcconf arguments (Linux, BSD).
type ndsudoArcconfCLI struct {
	*logger.Logger

	timeout time.Duration
}

func (e *ndsudoArcconfCLI) logicalDevices() ([]byte, error) {
	return ndexec.RunNDSudo(e.Logger, e.timeout, "arcconf-ld-info")
}

func (e *ndsudoArcconfCLI) physicalDevices() ([]byte, error) {
	return ndexec.RunNDSudo(e.Logger, e.timeout, "arcconf-pd-info")
}

// directArcconfCLI runs the arcconf binary directly (Windows).
type directArcconfCLI struct {
	*logger.Logger

	arcconfPath string
	timeout     time.Duration
}

func (e *directArcconfCLI) logicalDevices() ([]byte, error) {
	return ndexec.RunDirect(e.Logger, e.timeout, e.arcconfPath, "GETCONFIG", "1", "LD")
}

func (e *directArcconfCLI) physicalDevices() ([]byte, error) {
	return ndexec.RunDirect(e.Logger, e.timeout, e.arcconfPath, "GETCONFIG", "1", "PD")
}
