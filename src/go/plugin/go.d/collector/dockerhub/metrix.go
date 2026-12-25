// SPDX-License-Identifier: GPL-3.0-or-later

package dockerhub

import (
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
