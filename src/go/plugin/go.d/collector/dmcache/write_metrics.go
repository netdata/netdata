// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

// sectorSize is the unit of the block sizes in the status line, in bytes.
const sectorSize = 512

// write observes the status of one device, with block counts converted to bytes. A failed cache has a state but no
// counters: its other charts get no values.
func (m *deviceMetrics) write(dev *cacheDevice) {
	if dev.state != "" {
		m.state.Enable(string(dev.state))
	}
	if !dev.hasCounters() {
		return
	}

	metadataBlockBytes := dev.metadataBlockSectors * sectorSize
	cacheBlockBytes := dev.cacheBlockSectors * sectorSize

	m.metadataFree.Observe(float64((dev.metadataTotalBlocks - dev.metadataUsedBlocks) * metadataBlockBytes))
	m.metadataUsed.Observe(float64(dev.metadataUsedBlocks * metadataBlockBytes))
	m.cacheFree.Observe(float64((dev.cacheTotalBlocks - dev.cacheUsedBlocks) * cacheBlockBytes))
	m.cacheUsed.Observe(float64(dev.cacheUsedBlocks * cacheBlockBytes))
	m.dirty.Observe(float64(dev.dirtyBlocks * cacheBlockBytes))

	m.readHits.ObserveTotal(float64(dev.readHits))
	m.readMisses.ObserveTotal(float64(dev.readMisses))
	m.writeHits.ObserveTotal(float64(dev.writeHits))
	m.writeMisses.ObserveTotal(float64(dev.writeMisses))
	m.promotions.ObserveTotal(float64(dev.promotions * cacheBlockBytes))
	m.demotions.ObserveTotal(float64(dev.demotions * cacheBlockBytes))
}
