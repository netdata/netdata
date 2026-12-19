// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type deviceMetrics struct {
	name string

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

func newDeviceMetrics(store metrix.CollectorStore, name string) *deviceMetrics {
	meter := store.Write().SnapshotMeter("").WithLabels(metrix.Label{Key: "device", Value: name})
	return &deviceMetrics{
		name:         name,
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

func (m *deviceMetrics) write(dev *dmCacheDevice) {
	const sectorSize = 512
	metadataBlockBytes := dev.metaBlockSizeSectors * sectorSize
	cacheBlockBytes := dev.cacheBlockSizeSectors * sectorSize

	m.metadataFree.Observe(float64((dev.metaTotalBlocks - dev.metaUsedBlocks) * metadataBlockBytes))
	m.metadataUsed.Observe(float64(dev.metaUsedBlocks * metadataBlockBytes))
	m.cacheFree.Observe(float64((dev.cacheTotalBlocks - dev.cacheUsedBlocks) * cacheBlockBytes))
	m.cacheUsed.Observe(float64(dev.cacheUsedBlocks * cacheBlockBytes))
	m.dirty.Observe(float64(dev.dirtyBlocks * cacheBlockBytes))

	m.readHits.ObserveTotal(float64(dev.readHits))
	m.readMisses.ObserveTotal(float64(dev.readMisses))
	m.writeHits.ObserveTotal(float64(dev.writeHits))
	m.writeMisses.ObserveTotal(float64(dev.writeMisses))
	m.promotions.ObserveTotal(float64(dev.promotionsBlocks * cacheBlockBytes))
	m.demotions.ObserveTotal(float64(dev.demotionsBlocks * cacheBlockBytes))
}
