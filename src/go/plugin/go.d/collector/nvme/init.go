// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package nvme

func (c *Collector) initNVMeCLI() nvmeCLI {
	return &ndsudoNVMeCLI{
		Logger:  c.Logger,
		timeout: c.Timeout.Duration(),
	}
}
