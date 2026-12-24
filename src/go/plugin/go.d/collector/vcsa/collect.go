// SPDX-License-Identifier: GPL-3.0-or-later

package vcsa

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

func (c *Collector) collect(ctx context.Context) error {
	results, err := c.readHealth(ctx)
	if err != nil {
		return err
	}
	c.writeMetrics(results)
	return nil
}

type healthResult struct {
	state string
	err   error
}

// readHealth returns one result for each of c.checks, in the same order. It returns an error if all of them failed.
func (c *Collector) readHealth(ctx context.Context) ([]healthResult, error) {
	if err := c.client.EnsureSession(ctx); err != nil {
		return nil, err
	}

	results := make([]healthResult, len(c.checks))
	var wg sync.WaitGroup
	for i, check := range c.checks {
		wg.Go(func() {
			results[i].state, results[i].err = c.client.Health(ctx, check.component)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !slices.ContainsFunc(results, func(r healthResult) bool { return r.err == nil }) {
		return nil, fmt.Errorf("all health requests failed: %w", results[0].err)
	}
	c.warnAboutFailures(results)
	return results, nil
}

func (c *Collector) warnAboutFailures(results []healthResult) {
	for i, result := range results {
		if result.err != nil {
			component := string(c.checks[i].component)
			c.Limit("health:"+component, 1, time.Hour).Warningf("no health data for '%s': %v", component, result.err)
		}
	}
}
