// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import (
	"context"
	"fmt"
)

func (c *Collector) check(ctx context.Context) error {
	_, err := c.queryStats(ctx)
	return err
}

func (c *Collector) collect(ctx context.Context) error {
	s, err := c.queryStats(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(s)
	return nil
}

// queryStats runs varnishstat and parses its output. The host command cannot be canceled, so the context is checked
// again after it.
func (c *Collector) queryStats(ctx context.Context) (*stats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	output, err := c.varnishstat.run(ctx)
	if err != nil {
		return nil, fmt.Errorf("run varnishstat: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return parseVarnishstat(output)
}
