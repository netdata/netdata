// SPDX-License-Identifier: GPL-3.0-or-later

package zookeeper

import (
	"cmp"
	"context"
	"fmt"
)

func (c *Collector) check(ctx context.Context) error {
	_, err := c.readStats(ctx)
	return err
}

func (c *Collector) collect(ctx context.Context) error {
	stats, err := c.readStats(ctx)
	if err != nil {
		return err
	}

	c.metrics.write(stats)

	return nil
}

func (c *Collector) readStats(ctx context.Context) (*serverStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	stats, err := c.client.readStats()
	// When the job stops during the read, return the cancellation.
	if err := cmp.Or(ctx.Err(), err); err != nil {
		return nil, fmt.Errorf("read the ZooKeeper statistics: %w", err)
	}

	return stats, nil
}
