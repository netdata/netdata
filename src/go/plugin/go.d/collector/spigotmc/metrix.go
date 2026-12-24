// SPDX-License-Identifier: GPL-3.0-or-later

package spigotmc

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	players  metrix.SnapshotGauge
	tps1min  metrix.SnapshotGauge
	tps5min  metrix.SnapshotGauge
	tps15min metrix.SnapshotGauge
	memUsed  metrix.SnapshotGauge
	memAlloc metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		players:  meter.Gauge("players"),
		tps1min:  meter.Gauge("tps_1min"),
		tps5min:  meter.Gauge("tps_5min"),
		tps15min: meter.Gauge("tps_15min"),
		memUsed:  meter.Gauge("mem_used"),
		memAlloc: meter.Gauge("mem_alloc"),
	}
}

func (m *collectorMetrics) observe(s serverStats) {
	const (
		precision = 100 // The TPS chart uses integer hundredths.
		mib       = 1024 * 1024
	)

	m.players.Observe(s.players)
	m.tps1min.Observe(math.Trunc(s.tps1min * precision))
	m.tps5min.Observe(math.Trunc(s.tps5min * precision))
	m.tps15min.Observe(math.Trunc(s.tps15min * precision))
	m.memUsed.Observe(s.memUsed * mib)
	m.memAlloc.Observe(s.memAlloc * mib)
}
