// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

// ioPrecision is the divisor of the I/O charts in charts.yaml: they show three decimals.
const ioPrecision = 1000

type fieldValues = map[string]metrix.SampleValue

func (c *Collector) writeMetrics(stats *client.SelectedStatistics) {
	c.metrics.system.ObserveFields(systemValues(stats.System))
	c.writePools(stats.StoragePools)
	c.writeSDCs(stats.SDCs)
}

func (c *Collector) writePools(statsByID map[string]client.StoragePoolStatistics) {
	for id, metrics := range c.metrics.pools {
		pool, discovered := c.inventory.pools[id]
		stats, reported := statsByID[id]
		if !discovered || !reported {
			metrics.stats.ObservePoint(poolGap)
			continue
		}
		metrics.stats.ObserveFields(poolValues(stats, pool))
		metrics.highThreshold.Observe(float64(pool.CapacityAlertHighThreshold))
		metrics.criticalThreshold.Observe(float64(pool.CapacityAlertCriticalThreshold))
	}
}

func (c *Collector) writeSDCs(statsByID map[string]client.SDCStatistics) {
	for id, gauge := range c.metrics.sdcs {
		sdc, discovered := c.inventory.sdcs[id]
		stats, reported := statsByID[id]
		if !discovered || !reported {
			gauge.ObservePoint(sdcGap)
			continue
		}
		gauge.ObserveFields(sdcValues(stats, sdc))
	}
}

func systemValues(stats client.SystemStatistics) fieldValues {
	values := make(fieldValues)
	setCapacity(values, stats.CapacityStatistics)
	setPrimaryWorkload(values, stats)
	setRebalance(values, stats)
	setRebuild(values, stats)
	setSystemComponents(values, stats)
	return values
}

func poolValues(stats client.StoragePoolStatistics, pool client.StoragePool) fieldValues {
	values := make(fieldValues)
	setCapacity(values, stats.CapacityStatistics)
	values["capacity_utilization"] = poolUtilization(stats.CapacityStatistics, pool.SparePercentage) * 100
	values["num_of_devices"] = float64(stats.NumOfDevices)
	values["num_of_snapshots"] = float64(stats.NumOfSnapshots)
	values["num_of_volumes"] = float64(stats.NumOfVolumes)
	values["num_of_vtrees"] = float64(stats.NumOfVTrees)
	return values
}

func sdcValues(stats client.SDCStatistics, sdc client.SDC) fieldValues {
	read, write := stats.UserDataReadBwc, stats.UserDataWriteBwc
	var connected float64
	if sdc.MDMConnectionState == "Connected" {
		connected = 1
	}
	return fieldValues{
		"mdm_connection_state":  connected,
		"bandwidth_read":        bandwidth(read) * ioPrecision,
		"bandwidth_write":       bandwidth(write) * ioPrecision,
		"iops_read":             iops(read) * ioPrecision,
		"iops_write":            iops(write) * ioPrecision,
		"io_size_read":          ioSize(read) * ioPrecision,
		"io_size_write":         ioSize(write) * ioPrecision,
		"num_of_mapped_volumes": float64(stats.NumOfMappedVolumes),
	}
}

func setCapacity(values fieldValues, stats client.CapacityStatistics) {
	degraded := stats.DegradedFailedCapacityInKb + stats.DegradedHealthyCapacityInKb
	decreased := stats.MaxCapacityInKb - stats.CapacityLimitInKb
	// The ScaleIO dashboard shows this value as unused. The UnusedCapacityInKb statistic measures something else.
	unused := stats.MaxCapacityInKb -
		stats.ProtectedCapacityInKb -
		stats.InMaintenanceCapacityInKb -
		decreased -
		degraded -
		stats.FailedCapacityInKb -
		stats.SpareCapacityInKb -
		stats.UnreachableUnusedCapacityInKb -
		stats.SnapCapacityInUseOccupiedInKb

	values["capacity_total"] = float64(stats.MaxCapacityInKb)
	values["capacity_in_use"] = float64(stats.CapacityInUseInKb)
	values["capacity_thick_in_use"] = float64(stats.ThickCapacityInUseInKb)
	values["capacity_thin_in_use"] = float64(stats.ThinCapacityInUseInKb)
	values["capacity_snapshot"] = float64(stats.SnapCapacityInUseOccupiedInKb)
	values["capacity_spare"] = float64(stats.SpareCapacityInKb)
	values["capacity_decreased"] = float64(decreased)
	values["capacity_unused"] = float64(unused)
	values["capacity_available_for_volume_allocation"] = float64(stats.CapacityAvailableForVolumeAllocationInKb)

	values["capacity_protected"] = float64(stats.ProtectedCapacityInKb)
	values["capacity_in_maintenance"] = float64(stats.InMaintenanceCapacityInKb)
	values["capacity_degraded"] = float64(degraded)
	values["capacity_failed"] = float64(stats.FailedCapacityInKb)
	values["capacity_unreachable_unused"] = float64(stats.UnreachableUnusedCapacityInKb)
}

func setPrimaryWorkload(values fieldValues, stats client.SystemStatistics) {
	read, write := stats.PrimaryReadBwc, stats.PrimaryWriteBwc

	values["primary_bandwidth_read"] = bandwidth(read) * ioPrecision
	values["primary_bandwidth_write"] = bandwidth(write) * ioPrecision
	values["primary_bandwidth_total"] = (bandwidth(read) + bandwidth(write)) * ioPrecision
	values["primary_iops_read"] = iops(read) * ioPrecision
	values["primary_iops_write"] = iops(write) * ioPrecision
	values["primary_iops_total"] = (iops(read) + iops(write)) * ioPrecision
	values["primary_io_size_total"] = (ioSize(read) + ioSize(write)) * ioPrecision
}

func setRebalance(values fieldValues, stats client.SystemStatistics) {
	read, write := bandwidth(stats.RebalanceReadBwc), bandwidth(stats.RebalanceWriteBwc)
	pending := float64(stats.PendingRebalanceCapacityInKb)

	values["rebalance_bandwidth_read"] = read * ioPrecision
	values["rebalance_bandwidth_write"] = write * ioPrecision
	values["rebalance_pending_capacity"] = pending
	values["rebalance_time_until_finish"] = ratio(pending, read+write)
}

func setRebuild(values fieldValues, stats client.SystemStatistics) {
	read := bandwidth(stats.NormRebuildReadBwc) +
		bandwidth(stats.FwdRebuildReadBwc) +
		bandwidth(stats.BckRebuildReadBwc)
	write := bandwidth(stats.NormRebuildWriteBwc) +
		bandwidth(stats.FwdRebuildWriteBwc) +
		bandwidth(stats.BckRebuildWriteBwc)
	pending := stats.PendingNormRebuildCapacityInKb +
		stats.PendingFwdRebuildCapacityInKb +
		stats.PendingBckRebuildCapacityInKb

	values["rebuild_bandwidth_read"] = read * ioPrecision
	values["rebuild_bandwidth_write"] = write * ioPrecision
	values["rebuild_pending_capacity"] = float64(pending)
}

func setSystemComponents(values fieldValues, stats client.SystemStatistics) {
	values["num_of_devices"] = float64(stats.NumOfDevices)
	values["num_of_fault_sets"] = float64(stats.NumOfFaultSets)
	values["num_of_protection_domains"] = float64(stats.NumOfProtectionDomains)
	values["num_of_rfcache_devices"] = float64(stats.NumOfRfcacheDevices)
	values["num_of_sdc"] = float64(stats.NumOfSDCs)
	values["num_of_sds"] = float64(stats.NumOfSDSs)
	values["num_of_snapshots"] = float64(stats.NumOfSnapshots)
	values["num_of_storage_pools"] = float64(stats.NumOfStoragePools)
	values["num_of_volumes"] = float64(stats.NumOfVolumes)
	values["num_of_vtrees"] = float64(stats.NumOfVTrees)
	values["num_of_thick_base_volumes"] = float64(stats.NumOfThickBaseVolumes)
	values["num_of_thin_base_volumes"] = float64(stats.NumOfThinBaseVolumes)
	values["num_of_mapped_volumes"] = float64(stats.NumOfVolumes - stats.NumOfUnmappedVolumes)
	values["num_of_unmapped_volumes"] = float64(stats.NumOfUnmappedVolumes)
}

// poolUtilization returns the used percentage of the capacity that is not reserved as spare.
func poolUtilization(stats client.CapacityStatistics, sparePercentage int64) float64 {
	total := float64(stats.MaxCapacityInKb)
	spare := total / 100 * float64(sparePercentage)
	return ratio(float64(100*stats.CapacityInUseInKb), total-spare)
}

func bandwidth(b client.Bwc) float64 { return ratio(float64(b.TotalWeightInKb), float64(b.NumSeconds)) }
func iops(b client.Bwc) float64      { return ratio(float64(b.NumOccurred), float64(b.NumSeconds)) }
func ioSize(b client.Bwc) float64    { return ratio(float64(b.TotalWeightInKb), float64(b.NumOccurred)) }

func ratio(n, d float64) float64 {
	if d == 0 {
		return 0
	}
	return n / d
}
