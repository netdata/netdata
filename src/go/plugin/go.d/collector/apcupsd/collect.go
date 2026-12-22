// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import (
	"context"
	"errors"
	"fmt"
)

// check succeeds when the daemon returns a usable status report. It writes no metrics.
func (c *Collector) check(ctx context.Context) error {
	_, err := c.readStatusReport(ctx)
	return err
}

func (c *Collector) collect(ctx context.Context) error {
	report, err := c.readStatusReport(ctx)
	if err != nil {
		return err
	}

	c.writeMetrics(report)

	return nil
}

func (c *Collector) readStatusReport(ctx context.Context) (*statusReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	resp, err := c.client.status()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	report, err := parseStatusReport(resp)
	if err != nil {
		return nil, fmt.Errorf("parse apcupsd status: %w", err)
	}
	if report.status == "" {
		return nil, errors.New("apcupsd status report has no STATUS value")
	}

	return report, nil
}
