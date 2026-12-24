// SPDX-License-Identifier: GPL-3.0-or-later

package spigotmc

import "context"

func (c *Collector) collect(ctx context.Context) error {
	stats, err := c.queryServerStats(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(stats)
	return nil
}

func (c *Collector) queryServerStats(ctx context.Context) (*serverStats, error) {
	tpsReply, err := c.client.execute(ctx, cmdTPS)
	if err != nil {
		return nil, err
	}
	listReply, err := c.client.execute(ctx, cmdList)
	if err != nil {
		return nil, err
	}

	stats, err := parseServerStats(tpsReply, listReply)
	if err != nil {
		// The connection can be out of step: each command gets the reply to an earlier one.
		c.client.disconnect()
		return nil, err
	}
	return stats, nil
}
