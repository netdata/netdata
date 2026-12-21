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

// fetchRepositories requests every configured repository in parallel. It fails only when none of them answers; other
// failures leave their repositories out of the result and are logged at most once an hour.
func (c *Collector) fetchRepositories(ctx context.Context) ([]repositoryResult, error) {
	// Results follow the configured order, so each response is charted under the name it was requested by, even when
	// Docker Hub names the repository differently.
	results := make([]repositoryResult, len(c.targets))
	var wg sync.WaitGroup
	for i, target := range c.targets {
		wg.Go(func() {
			repo, err := c.fetchRepository(ctx, target.url)
			if err != nil {
				err = fmt.Errorf("fetch repository %q: %w", target.name, err)
			}
			results[i] = repositoryResult{repo: repo, err: err}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var failed int
	var firstErr error
	for _, res := range results {
		if res.err == nil {
			continue
		}
		failed++
		if firstErr == nil {
			firstErr = res.err
		}
	}
	switch {
	case failed == len(results):
		return nil, firstErr
	case failed > 0:
		c.Limit("dockerhub:fetch-repositories", 1, time.Hour).
			Warningf("%d of %d repositories failed: %v", failed, len(results), firstErr)
	}
	return results, nil
}
