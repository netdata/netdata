// SPDX-License-Identifier: GPL-3.0-or-later

package boinc

import (
	"context"
	"fmt"
)

func (c *Collector) collect(ctx context.Context) error {
	results, err := c.queryResults(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(results)
	return nil
}

// queryResults reads every task of the BOINC client over the connection kept between polls. A failed request
// closes the connection, and the next poll opens a new one.
func (c *Collector) queryResults(ctx context.Context) ([]taskResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.conn == nil {
		conn := c.newConn(c.Config, c.Logger)
		if err := conn.connect(); err != nil {
			return nil, fmt.Errorf("connect to the BOINC client: %w", err)
		}
		c.conn = conn
	}

	results, err := c.conn.getResults()
	if err != nil {
		c.disconnect()
		return nil, err
	}
	return results, ctx.Err()
}

func (c *Collector) disconnect() {
	if c.conn != nil {
		c.conn.disconnect()
		c.conn = nil
	}
}
