// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package storcli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

func (c *Collector) initStorCLI() (storCLI, error) {
	if runtime.GOOS != "windows" {
		return &ndsudoStorCLI{
			Logger:  c.Logger,
			timeout: c.Timeout.Duration(),
		}, nil
	}

	path, err := ndexec.FindBinary(
		[]string{"storcli", "storcli64", "StorCLI", "StorCLI64"},
		[]string{
			filepath.Join(os.Getenv("ProgramFiles"), "Broadcom", "StorCLI", "storcli64.exe"),
			filepath.Join(os.Getenv("ProgramFiles"), "LSI", "StorCLI", "storcli64.exe"),
			filepath.Join(os.Getenv("ProgramFiles(x86)"), "StorCLI", "storcli64.exe"),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("find the StorCLI binary: %w", err)
	}
	c.Debugf("found StorCLI at: %s", path)

	return &directStorCLI{
		Logger:     c.Logger,
		binaryPath: path,
		timeout:    c.Timeout.Duration(),
	}, nil
}
