// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ap

import (
	"os"
	"os/exec"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pathvalidate"
)

// initIW resolves binary_path: a command name is looked up in PATH, and the resolved binary must pass the
// ownership and permission checks for binaries the Agent runs.
func (c *Collector) initIW() (iwCLI, error) {
	binPath := c.BinaryPath

	if !filepath.IsAbs(binPath) {
		path, err := exec.LookPath(binPath)
		if err != nil {
			return nil, err
		}
		binPath = path
	}

	if _, err := os.Stat(binPath); err != nil {
		return nil, err
	}

	validatedPath, err := pathvalidate.ValidateBinaryPath(binPath)
	if err != nil {
		return nil, err
	}

	return &unprivilegedIW{
		Logger:  c.Logger,
		binPath: validatedPath,
		timeout: c.Timeout.Duration(),
	}, nil
}
