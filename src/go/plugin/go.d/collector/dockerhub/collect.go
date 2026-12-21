// SPDX-License-Identifier: GPL-3.0-or-later

package dockerhub

import (
	"context"
	"fmt"
	"sync"
	"time"
)

type repositoryResult struct {
	repo *repository
	err  error
}

func (c *Collector) fetchRepositories(ctx context.Context) ([]repositoryResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Keep responses in target order regardless of request completion order or API aliases.
	results := make([]repositoryResult, len(c.targets))
	var wg sync.WaitGroup
	for i := range c.targets {
		wg.Go(func() {
			results[i].repo, results[i].err = c.fetchRepository(ctx, c.targets[i].url)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var failed int
	var firstErr error
	for i, r := range results {
		if r.err != nil {
			failed++
			if firstErr == nil {
				firstErr = fmt.Errorf("fetch repository %q: %w", c.targets[i].name, r.err)
			}
		}
	}
	if failed == len(results) {
		return nil, firstErr
	}
	if failed > 0 {
		c.Limit("dockerhub:fetch-repositories", 1, time.Hour).
			Warningf("%d of %d repositories failed: %v", failed, len(results), firstErr)
	}
	return results, nil
}
