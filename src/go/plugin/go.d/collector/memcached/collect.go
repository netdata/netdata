// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import (
	"cmp"
	"context"
)

func (c *Collector) collect(ctx context.Context) error {
	stats, err := c.readStats(ctx)
	if err != nil {
		return err
	}
	c.metrics.observe(stats)
	return nil
}

// readStats uses the connection kept between collections. A failed query closes it, and the next collection opens a
// new one.
func (c *Collector) readStats(ctx context.Context) (serverStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.connect(); err != nil {
		return nil, err
	}

	stats, err := c.conn.queryStats()
	if err != nil {
		c.disconnect()
	}
	// When the job stops during the query, return the cancellation.
	if err := cmp.Or(ctx.Err(), err); err != nil {
		return nil, err
	}
	return stats, nil
}

func (c *Collector) connect() error {
	if c.conn != nil {
		return nil
	}

	conn := newStatsClient(c.Config)
	if err := conn.connect(); err != nil {
		return err
	}
	c.conn = conn

	return nil
}

func (c *Collector) disconnect() {
	if c.conn == nil {
		return
	}

	c.conn.disconnect()
	c.conn = nil
}
