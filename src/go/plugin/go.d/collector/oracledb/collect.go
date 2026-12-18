// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"context"
	"errors"
	"fmt"
)

// precision keeps three decimal places of fractional readings; charts.yaml divides them back.
const precision = 1000

// collect runs all four queries. Any query or parse failure fails the whole poll.
func (c *Collector) collect(ctx context.Context) (*snapshot, error) {
	s := newSnapshot()
	if err := c.collectSysMetrics(ctx, s); err != nil {
		return nil, fmt.Errorf("collect system metrics: %w", err)
	}
	if err := c.collectSysStat(ctx, s); err != nil {
		return nil, fmt.Errorf("collect activities: %w", err)
	}
	if err := c.collectWaitClass(ctx, s); err != nil {
		return nil, fmt.Errorf("collect wait time: %w", err)
	}
	if err := c.collectTablespace(ctx, s); err != nil {
		return nil, fmt.Errorf("collect tablespace: %w", err)
	}
	if s.empty() {
		return nil, errors.New("no metrics collected")
	}
	return s, nil
}
