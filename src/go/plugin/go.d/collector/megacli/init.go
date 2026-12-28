// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

func (c *Collector) initMegaCLI() (megaCLI, error) {
	if runtime.GOOS != "windows" {
		return &ndsudoMegaCLI{
			Logger:  c.Logger,
			timeout: c.Timeout.Duration(),
		}, nil
	}

	path, err := ndexec.FindBinary(
		[]string{"megacli", "MegaCli", "MegaCli64", "megacli64"},
		[]string{
			filepath.Join(os.Getenv("ProgramFiles"), "LSI", "MegaCLI", "MegaCli64.exe"),
			filepath.Join(os.Getenv("ProgramFiles"), "Broadcom", "MegaCLI", "MegaCli64.exe"),
			filepath.Join(os.Getenv("ProgramFiles(x86)"), "MegaCLI", "MegaCli64.exe"),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("find the MegaCLI binary: %w", err)
	}
	c.Debugf("found MegaCLI at: %s", path)

	return &directMegaCLI{
		Logger:     c.Logger,
		binaryPath: path,
		timeout:    c.Timeout.Duration(),
	}, nil
}
