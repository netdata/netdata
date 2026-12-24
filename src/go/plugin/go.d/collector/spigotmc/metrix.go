// SPDX-License-Identifier: GPL-3.0-or-later

package spigotmc

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// tpsPrecision keeps two decimals of the averages. charts.yaml divides by it.
const tpsPrecision = 100

type collectorMetrics struct {
	players  metrix.SnapshotGauge
	tps1min  metrix.SnapshotGauge
	tps5min  metrix.SnapshotGauge
	tps15min metrix.SnapshotGauge
	memUsed  metrix.SnapshotGauge
	memAlloc metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return &collectorMetrics{
		players:  meter.Gauge("players"),
		tps1min:  meter.Gauge("tps_1min"),
		tps5min:  meter.Gauge("tps_5min"),
		tps15min: meter.Gauge("tps_15min"),
		memUsed:  meter.Gauge("mem_used"),
		memAlloc: meter.Gauge("mem_alloc"),
	}
}

func (m *collectorMetrics) write(stats *serverStats) {
	m.players.Observe(stats.players)
	m.tps1min.Observe(math.Round(stats.tps1min * tpsPrecision))
	m.tps5min.Observe(math.Round(stats.tps5min * tpsPrecision))
	m.tps15min.Observe(math.Round(stats.tps15min * tpsPrecision))
	m.memUsed.Observe(stats.memoryUsed)
	m.memAlloc.Observe(stats.memoryAllocated)
}
