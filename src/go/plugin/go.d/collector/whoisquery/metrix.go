// SPDX-License-Identifier: GPL-3.0-or-later

package whoisquery

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	expiry        metrix.SnapshotGauge
	daysUntilWarn metrix.SnapshotGauge
	daysUntilCrit metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore, domain string) collectorMetrics {
	meter := store.Write().SnapshotMeter("").WithLabels(metrix.Label{
		Key:   "domain",
		Value: domain,
	})
	return collectorMetrics{
		expiry:        meter.Gauge("expiry"),
		daysUntilWarn: meter.Gauge("days_until_expiration_warning"),
		daysUntilCrit: meter.Gauge("days_until_expiration_critical"),
	}
}
