// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import "context"

func (c *Collector) collect(ctx context.Context) error {
	snap, err := c.fetchSnapshot(ctx)
	if err != nil {
		return err
	}
	c.chartedServers = c.selectChartedServers(snap.servers)

	c.metrics.uptime.Observe(float64(snap.uptime))
	c.metrics.writeThreads(snap.threads)
	for _, srv := range c.chartedServers {
		c.metrics.writeServer(&srv)
	}

	return nil
}
