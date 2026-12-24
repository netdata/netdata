// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import (
	"maps"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	uptime metrix.SnapshotGauge

	threadReads    metrix.SnapshotCounter
	threadWrites   metrix.SnapshotCounter
	threadAccepts  metrix.SnapshotCounter
	threadErrors   metrix.SnapshotCounter
	threadHangups  metrix.SnapshotCounter
	threadSessions metrix.SnapshotGauge
	threadZombies  metrix.SnapshotGauge
	threadFDs      metrix.SnapshotGauge

	threadsActive   metrix.SnapshotGauge
	threadsDraining metrix.SnapshotGauge
	threadsDormant  metrix.SnapshotGauge

	qcCacheHits      metrix.SnapshotCounter
	qcCacheMisses    metrix.SnapshotCounter
	qcCacheInserts   metrix.SnapshotCounter
	qcCacheEvictions metrix.SnapshotCounter

	serverState       metrix.StateSetInstrument
	serverConnections metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		meter:            meter,
		uptime:           meter.Gauge("uptime"),
		threadReads:      meter.Counter("threads_reads"),
		threadWrites:     meter.Counter("threads_writes"),
		threadAccepts:    meter.Counter("threads_accepts"),
		threadErrors:     meter.Counter("threads_errors"),
		threadHangups:    meter.Counter("threads_hangups"),
		threadSessions:   meter.Gauge("threads_sessions"),
		threadZombies:    meter.Gauge("threads_zombies"),
		threadFDs:        meter.Gauge("threads_current_fds"),
		threadsActive:    meter.Gauge("threads_active"),
		threadsDraining:  meter.Gauge("threads_draining"),
		threadsDormant:   meter.Gauge("threads_dormant"),
		qcCacheHits:      meter.Counter("threads_qc_cache_hits"),
		qcCacheMisses:    meter.Counter("threads_qc_cache_misses"),
		qcCacheInserts:   meter.Counter("threads_qc_cache_inserts"),
		qcCacheEvictions: meter.Counter("threads_qc_cache_evictions"),
		serverState: meter.StateSet("server_state",
			metrix.WithStateSetMode(metrix.ModeBitSet),
			metrix.WithStateSetStates(slices.Sorted(maps.Values(serverStates))...),
		),
		serverConnections: meter.Gauge("server_connections"),
	}
}
