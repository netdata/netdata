// SPDX-License-Identifier: GPL-3.0-or-later

package vcsa

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

type healthResult struct {
	status string
	err    error
}

func (c *Collector) readHealth(ctx context.Context) ([]healthResult, error) {
	if err := c.client.Ping(ctx); err != nil {
		return nil, fmt.Errorf("ping session: %w", err)
	}

	results := make([]healthResult, len(c.checks))
	var wg sync.WaitGroup
	for i, check := range c.checks {
		wg.Go(func() {
			results[i].status, results[i].err = check.read(c.client, ctx)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var failures []error
	for i, result := range results {
		if result.err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", c.checks[i].name, result.err))
		}
	}
	if len(failures) == len(results) {
		return nil, fmt.Errorf("all health checks failed: %w", errors.Join(failures...))
	}
	if len(failures) > 0 {
		c.Limit("vcsa:health", 1, time.Hour).Warningf("partial health data: %v", errors.Join(failures...))
	}
	return results, nil
}
