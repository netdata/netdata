// SPDX-License-Identifier: GPL-3.0-or-later

package tor

import (
	"context"
	"fmt"
)

func (c *Collector) collect(ctx context.Context) error {
	info, err := c.queryServerInfo(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(info)
	return nil
}

// queryServerInfo uses the connection kept between polls. A failed query closes it, and the next poll opens a new one.
func (c *Collector) queryServerInfo(ctx context.Context) (*serverInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.conn == nil {
		conn := newControlClient(c.Config)
		if err := conn.connect(); err != nil {
			return nil, err
		}
		c.conn = conn
	}

	info, err := c.conn.getServerInfo()
	if err != nil {
		c.disconnect()
		return nil, fmt.Errorf("GETINFO: %w", err)
	}
	return info, ctx.Err()
}

func (c *Collector) disconnect() {
	if c.conn != nil {
		c.conn.disconnect()
		c.conn = nil
	}
}
