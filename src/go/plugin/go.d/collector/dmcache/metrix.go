// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// deviceMetrics holds the instruments of one cache device.
type deviceMetrics struct {
	lastState cacheState // the last known state, to log a change once

	state metrix.StateSetInstrument

	cacheFree    metrix.SnapshotGauge
	cacheUsed    metrix.SnapshotGauge
	metadataFree metrix.SnapshotGauge
	metadataUsed metrix.SnapshotGauge
	dirty        metrix.SnapshotGauge

	readHits    metrix.SnapshotCounter
	readMisses  metrix.SnapshotCounter
	writeHits   metrix.SnapshotCounter
	writeMisses metrix.SnapshotCounter
	promotions  metrix.SnapshotCounter
	demotions   metrix.SnapshotCounter
}

func newDeviceMetrics(store metrix.CollectorStore, metricPrefix, name string) *deviceMetrics {
	meter := store.Write().SnapshotMeter(metricPrefix).WithLabels(metrix.Label{
		Key:   "device",
		Value: name,
	})
	return &deviceMetrics{
		state: meter.StateSet("cache_state",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(cacheStates...),
		),
		cacheFree:    meter.Gauge("cache_free_bytes"),
		cacheUsed:    meter.Gauge("cache_used_bytes"),
		metadataFree: meter.Gauge("metadata_free_bytes"),
		metadataUsed: meter.Gauge("metadata_used_bytes"),
		dirty:        meter.Gauge("dirty_bytes"),
		readHits:     meter.Counter("read_hits"),
		readMisses:   meter.Counter("read_misses"),
		writeHits:    meter.Counter("write_hits"),
		writeMisses:  meter.Counter("write_misses"),
		promotions:   meter.Counter("promotions_bytes"),
		demotions:    meter.Counter("demotions_bytes"),
	}
}
