// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"os"
	"runtime"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent"
)

const (
	replacementCheckInterval = time.Second
	replacementStopTimeout   = 10 * time.Second
)

// stopWhenReplaced waits until the plugin's executable is removed or replaced,
// closes replaced and stops all jobs, including any job started after a
// configuration reload. A running process can outlive its executable.
func stopWhenReplaced(a *agent.Agent, replaced chan<- struct{}) {
	path, running, err := runningExecutable()
	if err != nil {
		os.Exit(1)
	}
	for isInstalled(path, running) {
		time.Sleep(replacementCheckInterval)
	}

	close(replaced)
	a.Info("java.plugin removed or replaced, stopping Java monitoring")

	ctx, cancel := context.WithTimeout(context.Background(), replacementStopTimeout)
	defer cancel()
	if err := a.Terminate(ctx); err != nil {
		os.Exit(1)
	}
}

// runningExecutable returns the installed path and the identity of the running
// image. On Linux, /proc/self/exe identifies the image even after a replacement.
func runningExecutable() (string, os.FileInfo, error) {
	path, err := os.Executable()
	if err != nil {
		return "", nil, err
	}
	image := path
	if runtime.GOOS == "linux" {
		image = "/proc/self/exe"
	}
	running, err := os.Stat(image)
	return path, running, err
}

func isInstalled(path string, running os.FileInfo) bool {
	installed, err := os.Stat(path)
	return err == nil && os.SameFile(running, installed)
}
