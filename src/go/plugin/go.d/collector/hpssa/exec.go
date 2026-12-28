// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// ssacli runs the HPE Smart Storage Administrator CLI.
type ssacli interface {
	// showConfig reports all controllers with their arrays and drives.
	showConfig() ([]byte, error)
}

// ndsudoSsacli runs ssacli as root through ndsudo (Linux, BSD).
type ndsudoSsacli struct {
	*logger.Logger

	timeout time.Duration
}

func (s *ndsudoSsacli) showConfig() ([]byte, error) {
	return ndexec.RunNDSudo(s.Logger, s.timeout, "ssacli-controllers-info")
}

// directSsacli runs the ssacli binary directly (Windows).
type directSsacli struct {
	*logger.Logger

	binaryPath string
	timeout    time.Duration
}

func (s *directSsacli) showConfig() ([]byte, error) {
	return ndexec.RunDirect(s.Logger, s.timeout, s.binaryPath, "ctrl", "all", "show", "config", "detail")
}
