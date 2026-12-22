// SPDX-License-Identifier: GPL-3.0-or-later

package ipfs

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	bandwidthIn          metrix.SnapshotCounter
	bandwidthOut         metrix.SnapshotCounter
	peers                metrix.SnapshotGauge
	datastoreUsedPercent metrix.SnapshotGauge
	repoSize             metrix.SnapshotGauge
	repoObjects          metrix.SnapshotGauge
	pinnedObjects        metrix.SnapshotGauge
	recursivePins        metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		bandwidthIn:          meter.Counter("bandwidth_in"),
		bandwidthOut:         meter.Counter("bandwidth_out"),
		peers:                meter.Gauge("peers"),
		datastoreUsedPercent: meter.Gauge("datastore_used_percent"),
		repoSize:             meter.Gauge("repo_size"),
		repoObjects:          meter.Gauge("repo_objects"),
		pinnedObjects:        meter.Gauge("pinned_objects"),
		recursivePins:        meter.Gauge("recursive_pins"),
	}
}

func (m *collectorMetrics) write(stats *ipfsStats) {
	m.bandwidthIn.ObserveTotal(float64(stats.bandwidth.TotalIn))
	m.bandwidthOut.ObserveTotal(float64(stats.bandwidth.TotalOut))
	m.peers.Observe(float64(stats.peers))

	if repo := stats.repo; repo != nil {
		var used int64
		if repo.StorageMax > 0 {
			used = repo.RepoSize * 100 / repo.StorageMax
		}
		m.datastoreUsedPercent.Observe(float64(used))
		m.repoSize.Observe(float64(repo.RepoSize))
		m.repoObjects.Observe(float64(repo.NumObjects))
	}
	if pins := stats.pins; pins != nil {
		var recursive int
		for _, pin := range pins.Keys {
			if pin.Type == "recursive" {
				recursive++
			}
		}
		m.pinnedObjects.Observe(float64(len(pins.Keys)))
		m.recursivePins.Observe(float64(recursive))
	}
}
