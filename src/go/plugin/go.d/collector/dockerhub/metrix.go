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
	complete := true
	now := time.Now()
	for i, r := range results {
		if r.err != nil {
			complete = false
			continue
		}
		m := c.targets[i].metrics
		m.pulls.ObserveTotal(float64(r.repo.PullCount))
		m.stars.Observe(float64(r.repo.StarCount))
		m.status.Observe(float64(r.repo.Status))
		m.lastUpdated.Observe(float64(now.Sub(r.repo.LastUpdated) / time.Second))
		sum += r.repo.PullCount
	}
	if complete {
		c.pullSum.Observe(float64(sum))
	}
}
