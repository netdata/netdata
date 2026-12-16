// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"fmt"
)

func (c *Collector) collect(ctx context.Context) error {
	if err := c.readQueries(ctx); err != nil {
		return err
	}

	for _, q := range c.queries {
		q.duration.Observe(float64(q.elapsed.Milliseconds()))
	}
	for _, block := range c.blocks {
		block.write()
	}
	return nil
}

// readQueries runs every query once and adds the rows to the metric blocks that use it. It
// publishes nothing. One failed query fails the whole read.
func (c *Collector) readQueries(ctx context.Context) error {
	if err := c.ensureConnection(ctx); err != nil {
		return err
	}

	for _, block := range c.blocks {
		block.startRead()
	}
	for _, q := range c.queries {
		if err := c.readQuery(ctx, q); err != nil {
			return fmt.Errorf("%s failed: %w", q.title, err)
		}
	}
	for _, block := range c.blocks {
		block.completeRead()
	}
	return nil
}
