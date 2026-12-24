// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package postfix

import (
	"context"
	"fmt"
)

func (c *Collector) check(ctx context.Context) error {
	_, err := c.queryQueue(ctx)
	return err
}

func (c *Collector) collect(ctx context.Context) error {
	queue, err := c.queryQueue(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(queue)
	return nil
}

func (c *Collector) queryQueue(ctx context.Context) (queueSummary, error) {
	output, err := c.postqueue.listQueue(ctx)
	if err != nil {
		return queueSummary{}, fmt.Errorf("list the mail queue: %w", err)
	}
	return parseQueueSummary(output)
}
