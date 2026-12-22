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
