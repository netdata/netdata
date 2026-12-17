// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import (
	"context"
	"fmt"
)

// check tracks the disks it finds, so a disk or a temperature that is missing from the first collection still has its
// chart.
func (c *Collector) check(ctx context.Context) error {
	readings, err := c.readDisks(ctx)
	if err != nil {
		return err
	}

	c.trackDisks(readings)

	return nil
}

func (c *Collector) collect(ctx context.Context) error {
	readings, err := c.readDisks(ctx)
	if err != nil {
		return err
	}

	c.trackDisks(readings)
	c.writeMetrics(readings)

	return nil
}

// readDisks returns the readings by disk ID. A running query cannot be canceled, so the context is checked before and
// after it.
func (c *Collector) readDisks(ctx context.Context) (map[string]*diskReading, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	response, err := c.daemon.readResponse()
	if err != nil {
		return nil, fmt.Errorf("read from the hddtemp daemon: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	readings, skipped, err := parseResponse(response)
	if err != nil {
		return nil, err
	}
	for _, path := range skipped {
		c.Debugf("skipping disk %q: its path has no directory or no name", path)
	}

	return readings, nil
}
