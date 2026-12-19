// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

func (c *Collector) initDmsetup() dmsetupCLI {
	return &ndsudoDmsetup{
		Logger:  c.Logger,
		timeout: c.Timeout.Duration(),
	}
}
