// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

func (c *Collector) initVarnishstat() varnishstatRunner {
	if c.DockerContainer != "" {
		return &dockerVarnishstat{
			timeout:      c.Timeout.Duration(),
			instanceName: c.InstanceName,
			container:    c.DockerContainer,
		}
	}
	return &ndsudoVarnishstat{
		Logger:       c.Logger,
		timeout:      c.Timeout.Duration(),
		instanceName: c.InstanceName,
	}
}
