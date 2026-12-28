// SPDX-License-Identifier: GPL-3.0-or-later

package ipfs

func (m *collectorMetrics) write(stats *nodeStats) {
	m.bandwidthIn.ObserveTotal(float64(stats.bandwidth.TotalIn))
	m.bandwidthOut.ObserveTotal(float64(stats.bandwidth.TotalOut))
	m.peers.Observe(float64(stats.peers))
	if stats.repo != nil {
		m.writeRepo(stats.repo)
	}
	if stats.pins != nil {
		m.writePins(stats.pins)
	}
}

func (m *collectorMetrics) writeRepo(repo *repoStats) {
	m.datastoreUsedPercent.Observe(float64(repo.usedPercent()))
	m.repoSize.Observe(float64(repo.RepoSize))
	m.repoObjects.Observe(float64(repo.NumObjects))
}

func (m *collectorMetrics) writePins(pins *pinStats) {
	m.pinnedObjects.Observe(float64(pins.total))
	m.recursivePins.Observe(float64(pins.recursive))
}

// usedPercent is a whole percent. It is 0 for a repository without a size limit.
func (s *repoStats) usedPercent() uint64 {
	if s.StorageMax == 0 {
		return 0
	}
	return s.RepoSize * 100 / s.StorageMax
}
