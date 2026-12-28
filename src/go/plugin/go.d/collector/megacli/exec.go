// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

import (
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// megaCLI runs the MegaCLI queries on all adapters.
type megaCLI interface {
	listAdapters() ([]byte, error)
	listBBUs() ([]byte, error)
}

// ndsudoMegaCLI runs MegaCLI as root through ndsudo (Linux, BSD).
type ndsudoMegaCLI struct {
	*logger.Logger

	timeout time.Duration
}

func (m *ndsudoMegaCLI) listAdapters() ([]byte, error) {
	return ndexec.RunNDSudo(m.Logger, m.timeout, "megacli-disk-info")
}

func (m *ndsudoMegaCLI) listBBUs() ([]byte, error) {
	return ndexec.RunNDSudo(m.Logger, m.timeout, "megacli-battery-info")
}

// directMegaCLI runs the MegaCLI binary directly (Windows).
type directMegaCLI struct {
	*logger.Logger

	binaryPath string
	timeout    time.Duration
}

func (m *directMegaCLI) listAdapters() ([]byte, error) {
	return ndexec.RunDirect(m.Logger, m.timeout, m.binaryPath, "-LDPDInfo", "-aAll", "-NoLog")
}

func (m *directMegaCLI) listBBUs() ([]byte, error) {
	return ndexec.RunDirect(m.Logger, m.timeout, m.binaryPath, "-AdpBbuCmd", "-aAll", "-NoLog")
}
