// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

func (c *Collector) initDmsetupCLI() dmsetupCli {
	return &dmsetupExec{
		Logger:  c.Logger,
		timeout: c.Timeout.Duration(),
	}
}
