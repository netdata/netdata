// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package storcli

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// storCLI runs the StorCLI queries on all controllers. The output is JSON.
type storCLI interface {
	showControllers() ([]byte, error)
	showDrives() ([]byte, error)
}

// ndsudoStorCLI runs StorCLI as root through ndsudo (Linux, BSD).
type ndsudoStorCLI struct {
	*logger.Logger

	timeout time.Duration
}

func (s *ndsudoStorCLI) showControllers() ([]byte, error) {
	return ndexec.RunNDSudo(s.Logger, s.timeout, "storcli-controllers-info")
}

func (s *ndsudoStorCLI) showDrives() ([]byte, error) {
	return ndexec.RunNDSudo(s.Logger, s.timeout, "storcli-drives-info")
}

// directStorCLI runs the StorCLI binary directly (Windows).
type directStorCLI struct {
	*logger.Logger

	binaryPath string
	timeout    time.Duration
}

func (s *directStorCLI) showControllers() ([]byte, error) {
	return ndexec.RunDirect(s.Logger, s.timeout, s.binaryPath, "/cALL", "show", "all", "J", "nolog")
}

func (s *directStorCLI) showDrives() ([]byte, error) {
	return ndexec.RunDirect(s.Logger, s.timeout, s.binaryPath, "/cALL/eALL/sALL", "show", "all", "J", "nolog")
}
