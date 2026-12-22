// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import (
	"context"
	"fmt"
)

func (c *Collector) collect(ctx context.Context) error {
	if err := c.poll(ctx); err != nil {
		return err
	}
	c.metrics.write(c.controllers)
	return nil
}

// poll replaces the tracked hardware with a new report. A failed poll keeps the last one, so it cannot retire charts.
func (c *Collector) poll(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	output, err := c.cli.showConfig()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("query controllers: %w", err)
	}
	controllers, err := parseReport(output)
	if err != nil {
		return fmt.Errorf("parse the ssacli report: %w", err)
	}
	c.trackHardware(controllers)
	return nil
}
