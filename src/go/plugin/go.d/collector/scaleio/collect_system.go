// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

func systemValues(s client.SystemStatistics) map[string]metrix.SampleValue {
	values := capacityValues(s.CapacityStatistics)

	read, write := s.PrimaryReadBwc, s.PrimaryWriteBwc
	readBW, writeBW := bandwidth(read), bandwidth(write)
	readIOPS, writeIOPS := iops(read), iops(write)
	values["primary_bandwidth_read"] = readBW * ioPrecision
	values["primary_bandwidth_write"] = writeBW * ioPrecision
	values["primary_bandwidth_total"] = (readBW + writeBW) * ioPrecision
	values["primary_iops_read"] = readIOPS * ioPrecision
	values["primary_iops_write"] = writeIOPS * ioPrecision
	values["primary_iops_total"] = (readIOPS + writeIOPS) * ioPrecision
	values["primary_io_size_total"] = (ioSize(read) + ioSize(write)) * ioPrecision

	rebalanceRead, rebalanceWrite := bandwidth(s.RebalanceReadBwc), bandwidth(s.RebalanceWriteBwc)
	values["rebalance_bandwidth_read"] = rebalanceRead * ioPrecision
	values["rebalance_bandwidth_write"] = rebalanceWrite * ioPrecision
	values["rebalance_pending_capacity"] = float64(s.PendingRebalanceCapacityInKb)
	values["rebalance_time_until_finish"] = ratio(float64(s.PendingRebalanceCapacityInKb), rebalanceRead+rebalanceWrite)

	rebuildRead := bandwidth(s.NormRebuildReadBwc) + bandwidth(s.FwdRebuildReadBwc) + bandwidth(s.BckRebuildReadBwc)
	rebuildWrite := bandwidth(s.NormRebuildWriteBwc) + bandwidth(s.FwdRebuildWriteBwc) + bandwidth(s.BckRebuildWriteBwc)
	values["rebuild_bandwidth_read"] = rebuildRead * ioPrecision
	values["rebuild_bandwidth_write"] = rebuildWrite * ioPrecision
	pending := s.PendingFwdRebuildCapacityInKb + s.PendingBckRebuildCapacityInKb + s.PendingNormRebuildCapacityInKb
	values["rebuild_pending_capacity"] = float64(pending)

	values["num_of_devices"] = float64(s.NumOfDevices)
	values["num_of_fault_sets"] = float64(s.NumOfFaultSets)
	values["num_of_protection_domains"] = float64(s.NumOfProtectionDomains)
	values["num_of_rfcache_devices"] = float64(s.NumOfRfcacheDevices)
	values["num_of_sdc"] = float64(s.NumOfSdc)
	values["num_of_sds"] = float64(s.NumOfSds)
	values["num_of_snapshots"] = float64(s.NumOfSnapshots)
	values["num_of_storage_pools"] = float64(s.NumOfStoragePools)
	values["num_of_volumes"] = float64(s.NumOfVolumes)
	values["num_of_vtrees"] = float64(s.NumOfVtrees)
	values["num_of_thick_base_volumes"] = float64(s.NumOfThickBaseVolumes)
	values["num_of_thin_base_volumes"] = float64(s.NumOfThinBaseVolumes)
	values["num_of_unmapped_volumes"] = float64(s.NumOfUnmappedVolumes)
	values["num_of_mapped_volumes"] = float64(s.NumOfVolumes - s.NumOfUnmappedVolumes)
	return values
}
