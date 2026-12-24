// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import (
	"cmp"
	"context"
	"fmt"
)

func (c *Collector) check(ctx context.Context) error {
	_, err := c.readWorkers(ctx)
	return err
}

func (c *Collector) collect(ctx context.Context) error {
	workers, err := c.readWorkers(ctx)
	if err != nil {
		return err
	}

	c.writeMetrics(workers)

	return nil
}

func (c *Collector) readWorkers(ctx context.Context) ([]workerStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	reply, err := c.client.readReply()
	// When the job stops during the read, return the cancellation.
	if err := cmp.Or(ctx.Err(), err); err != nil {
		return nil, fmt.Errorf("read the uWSGI statistics: %w", err)
	}

	return parseWorkers(reply)
}
