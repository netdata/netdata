// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

func (c *Collector) initSsacli() (ssacli, error) {
	if runtime.GOOS != "windows" {
		return &ndsudoSsacli{
			Logger:  c.Logger,
			timeout: c.Timeout.Duration(),
		}, nil
	}

	path, err := ndexec.FindBinary(
		[]string{"ssacli", "SSACLI", "hpssacli"},
		[]string{
			filepath.Join(os.Getenv("ProgramFiles"), "Smart Storage Administrator", "ssacli", "bin", "ssacli.exe"),
			filepath.Join(os.Getenv("ProgramFiles"), "HP", "hpssacli", "bin", "hpssacli.exe"),
			filepath.Join(os.Getenv("ProgramFiles"), "Compaq", "Hpacucli", "Bin", "hpacucli.exe"),
			filepath.Join(os.Getenv("ProgramFiles(x86)"), "Smart Storage Administrator", "ssacli", "bin", "ssacli.exe"),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("find the ssacli binary: %w", err)
	}
	c.Debugf("found ssacli at: %s", path)

	return &directSsacli{
		Logger:     c.Logger,
		binaryPath: path,
		timeout:    c.Timeout.Duration(),
	}, nil
}
