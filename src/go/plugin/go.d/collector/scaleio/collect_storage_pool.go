// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

func (c *Collector) collectStoragePools(stats map[string]client.StoragePoolStatistics) {
	for id, m := range c.pools {
		pool, discovered := c.discovered.pools[id]
		s, reported := stats[id]
		if !discovered || !reported {
			// Leave the last chart variables intact until the pool reports again.
			m.stats.ObservePoint(missingPool)
			continue
		}
		m.stats.ObserveFields(poolValues(s, pool))
		m.high.Observe(float64(pool.CapacityAlertHighThreshold))
		m.critical.Observe(float64(pool.CapacityAlertCriticalThreshold))
	}
}

func poolValues(s client.StoragePoolStatistics, pool client.StoragePool) map[string]metrix.SampleValue {
	values := capacityValues(s.CapacityStatistics)
	spare := float64(s.MaxCapacityInKb) / 100 * float64(pool.SparePercentage)
	usedPercent := ratio(float64(100*s.CapacityInUseInKb), float64(s.MaxCapacityInKb)-spare)
	values["capacity_utilization"] = usedPercent * 100
	values["num_of_devices"] = float64(s.NumOfDevices)
	values["num_of_snapshots"] = float64(s.NumOfSnapshots)
	values["num_of_volumes"] = float64(s.NumOfVolumes)
	values["num_of_vtrees"] = float64(s.NumOfVtrees)
	return values
}
