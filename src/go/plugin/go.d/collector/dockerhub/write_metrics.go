// SPDX-License-Identifier: GPL-3.0-or-later

package dockerhub

import (
	"time"
)

func (c *Collector) writeMetrics(results []repositoryResult) {
	now := time.Now()
	var pullSum int64
	var pullCounts int
	for i, res := range results {
		if res.err != nil {
			continue
		}
		c.targets[i].metrics.observe(res.repo, now)
		if n := res.repo.PullCount; n != nil {
			pullSum += *n
			pullCounts++
		}
	}
	// A total over only some repositories would read as a drop in pulls.
	if pullCounts == len(c.targets) {
		c.pullSum.Observe(float64(pullSum))
	}
}

func (m repositoryMetrics) observe(repo *repository, now time.Time) {
	if n := repo.PullCount; n != nil {
		m.pulls.ObserveTotal(float64(*n))
	}
	if n := repo.StarCount; n != nil {
		m.stars.Observe(float64(*n))
	}
	if n := repo.Status; n != nil {
		m.status.Observe(float64(*n))
	}
	m.lastUpdated.Observe(float64(now.Sub(repo.LastUpdated) / time.Second))
}
