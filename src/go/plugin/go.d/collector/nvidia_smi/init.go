// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pathvalidate"
)

func (c *Collector) initSMIExec() (smiExec, error) {
	path, err := findNvidiaSMI(c.BinaryPath)
	if err != nil {
		return nil, fmt.Errorf("find nvidia-smi: %w", err)
	}

	path, err = pathvalidate.ValidateBinaryPath(path)
	if err != nil {
		return nil, err
	}

	return newSMIExec(path, c.Config, c.Logger)
}

// findNvidiaSMI returns the configured path if it exists. Otherwise, it searches PATH and, on Windows, the directories
// the NVIDIA driver installs nvidia-smi to.
func findNvidiaSMI(configuredPath string) (string, error) {
	if configuredPath != "" {
		if _, err := os.Stat(configuredPath); !errors.Is(err, fs.ErrNotExist) {
			return configuredPath, nil
		}
	}

	var installPaths []string
	if runtime.GOOS == "windows" {
		installPaths = []string{
			filepath.Join(os.Getenv("ProgramFiles"), "NVIDIA Corporation", "NVSMI", "nvidia-smi.exe"),
			filepath.Join(os.Getenv("SystemRoot"), "System32", "nvidia-smi.exe"),
		}
	}
	return ndexec.FindBinary([]string{"nvidia-smi"}, installPaths)
}
