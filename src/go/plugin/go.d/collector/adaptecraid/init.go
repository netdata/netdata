// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package adaptecraid

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

func (c *Collector) initArcconfCLI() (arcconfCLI, error) {
	if runtime.GOOS != "windows" {
		return &ndsudoArcconfCLI{
			Logger:  c.Logger,
			timeout: c.Timeout.Duration(),
		}, nil
	}

	path, err := ndexec.FindBinary(
		[]string{"arcconf", "ARCCONF"},
		[]string{
			filepath.Join(os.Getenv("ProgramFiles"), "Adaptec", "ARCCONF", "arcconf.exe"),
			filepath.Join(os.Getenv("ProgramFiles"), "Microsemi", "ARCCONF", "arcconf.exe"),
			filepath.Join(os.Getenv("ProgramFiles(x86)"), "Adaptec", "ARCCONF", "arcconf.exe"),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("arcconf: %w", err)
	}
	c.Debugf("found arcconf at: %s", path)

	return &directArcconfCLI{
		Logger:      c.Logger,
		arcconfPath: path,
		timeout:     c.Timeout.Duration(),
	}, nil
}
