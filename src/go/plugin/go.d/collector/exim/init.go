// SPDX-License-Identifier: GPL-3.0-or-later

package exim

func (c *Collector) initEximExec() eximBinary {
	return &eximExec{
		Logger:  c.Logger,
		timeout: c.Timeout.Duration(),
	}
}
