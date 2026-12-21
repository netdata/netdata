// SPDX-License-Identifier: GPL-3.0-or-later

package dockerhub

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type repositoryMetrics struct {
	pulls       metrix.SnapshotCounter
	stars       metrix.SnapshotGauge
	status      metrix.SnapshotGauge
	lastUpdated metrix.SnapshotGauge
}

func newRepositoryMetrics(meter metrix.SnapshotMeter, name string) repositoryMetrics {
	meter = meter.WithLabels(metrix.Label{
		Key:   "repository",
		Value: name,
	})
	return repositoryMetrics{
		pulls:       meter.Counter("pull_count"),
		stars:       meter.Gauge("star_count"),
		status:      meter.Gauge("status"),
		lastUpdated: meter.Gauge("last_updated"),
	}
}

func (c *Collector) writeMetrics(results []repositoryResult) {
	var sum int64
	var pullCounts int
	now := time.Now()
	for i, r := range results {
		if r.err != nil {
			continue
		}
		m := c.targets[i].metrics
		if n := r.repo.PullCount; n != nil {
			m.pulls.ObserveTotal(float64(*n))
			sum += *n
			pullCounts++
		}
		if n := r.repo.StarCount; n != nil {
			m.stars.Observe(float64(*n))
		}
		if status := r.repo.Status; status != nil {
			m.status.Observe(float64(*status))
		}
		m.lastUpdated.Observe(float64(now.Sub(r.repo.LastUpdated) / time.Second))
	}
	if pullCounts == len(c.targets) {
		c.pullSum.Observe(float64(sum))
	}
}
