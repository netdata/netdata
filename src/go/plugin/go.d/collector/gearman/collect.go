// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"cmp"
	"context"
	"fmt"
)

// serverStats holds the replies of one collection. Gearman can list a function in only one of them, when a client
// creates or drops it between the two commands.
type serverStats struct {
	status         []functionStatus
	priorityStatus []functionPriorityStatus
}

// collect writes no metrics when a command fails.
func (c *Collector) collect(ctx context.Context) error {
	stats, err := c.readServerStats(ctx)
	if err := cmp.Or(ctx.Err(), err); err != nil {
		// When the job stops during the collection, this is the cancellation, not the failure it caused.
		return err
	}

	c.updateFunctions(stats)
	c.writeMetrics(stats)

	return nil
}

// readServerStats connects when needed and runs both commands.
func (c *Collector) readServerStats(ctx context.Context) (*serverStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.connect(); err != nil {
		return nil, err
	}

	status, err := c.conn.queryStatus()
	if err != nil {
		c.disconnect()
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	priorityStatus, err := c.conn.queryPriorityStatus()
	if err != nil {
		c.disconnect()
		return nil, err
	}

	return &serverStats{
		status:         status,
		priorityStatus: priorityStatus,
	}, nil
}

func (c *Collector) connect() error {
	if c.conn != nil {
		return nil
	}

	conn := c.newConn(c.Config)
	if err := conn.connect(); err != nil {
		return fmt.Errorf("connect to gearmand: %w", err)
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
