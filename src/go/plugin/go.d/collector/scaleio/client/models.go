// SPDX-License-Identifier: GPL-3.0-or-later

package client

// Instances is the part of the /api/instances response that Netdata uses.
type Instances struct {
	StoragePools []StoragePool `json:"storagePoolList"`
	SDCs         []SDC         `json:"sdcList"`
}

type StoragePool struct {
	ID                             string `json:"id"`
	Name                           string `json:"name"`
	SparePercentage                int64  `json:"sparePercentage"`
	CapacityAlertHighThreshold     int64  `json:"capacityAlertHighThreshold"`
	CapacityAlertCriticalThreshold int64  `json:"capacityAlertCriticalThreshold"`
}

// SDC is a ScaleIO Data Client: a host that uses the volumes.
type SDC struct {
	ID                 string `json:"id"`
	IP                 string `json:"sdcIp"`
	MDMConnectionState string `json:"mdmConnectionState"`
}

// SelectedStatistics is the response to statisticsQuery. The maps have the object ID as the key.
type SelectedStatistics struct {
	System       SystemStatistics                 `json:"System"`
	StoragePools map[string]StoragePoolStatistics `json:"StoragePool"`
	SDCs         map[string]SDCStatistics         `json:"Sdc"`
}

type SystemStatistics struct {
	CapacityStatistics

	NumOfDevices           int64 `json:"numOfDevices"`
	NumOfFaultSets         int64 `json:"numOfFaultSets"`
	NumOfProtectionDomains int64 `json:"numOfProtectionDomains"`
	NumOfRfcacheDevices    int64 `json:"numOfRfcacheDevices"`
	NumOfSDCs              int64 `json:"numOfSdc"`
	NumOfSDSs              int64 `json:"numOfSds"`
	NumOfSnapshots         int64 `json:"numOfSnapshots"`
	NumOfStoragePools      int64 `json:"numOfStoragePools"`
	NumOfVolumes           int64 `json:"numOfVolumes"`
	NumOfVTrees            int64 `json:"numOfVtrees"`
	NumOfThickBaseVolumes  int64 `json:"numOfThickBaseVolumes"`
	NumOfThinBaseVolumes   int64 `json:"numOfThinBaseVolumes"`
	NumOfUnmappedVolumes   int64 `json:"numOfUnmappedVolumes"`

	// I/O between the SDSs and their devices for the primary copy of the data.
	PrimaryReadBwc  Bwc `json:"primaryReadBwc"`
	PrimaryWriteBwc Bwc `json:"primaryWriteBwc"`

	RebalanceReadBwc             Bwc   `json:"rebalanceReadBwc"`
	RebalanceWriteBwc            Bwc   `json:"rebalanceWriteBwc"`
	PendingRebalanceCapacityInKb int64 `json:"pendingRebalanceCapacityInKb"`

	// A forward rebuild starts when a node or a disk fails, a backward rebuild when it is back.
	FwdRebuildReadBwc              Bwc   `json:"fwdRebuildReadBwc"`
	FwdRebuildWriteBwc             Bwc   `json:"fwdRebuildWriteBwc"`
	PendingFwdRebuildCapacityInKb  int64 `json:"pendingFwdRebuildCapacityInKb"`
	BckRebuildReadBwc              Bwc   `json:"bckRebuildReadBwc"`
	BckRebuildWriteBwc             Bwc   `json:"bckRebuildWriteBwc"`
	PendingBckRebuildCapacityInKb  int64 `json:"pendingBckRebuildCapacityInKb"`
	NormRebuildReadBwc             Bwc   `json:"normRebuildReadBwc"`
	NormRebuildWriteBwc            Bwc   `json:"normRebuildWriteBwc"`
	PendingNormRebuildCapacityInKb int64 `json:"pendingNormRebuildCapacityInKb"`
}

type StoragePoolStatistics struct {
	CapacityStatistics

	NumOfDevices   int64 `json:"numOfDevices"`
	NumOfSnapshots int64 `json:"numOfSnapshots"`
	NumOfVolumes   int64 `json:"numOfVolumes"`
	NumOfVTrees    int64 `json:"numOfVtrees"`
}

type SDCStatistics struct {
	NumOfMappedVolumes int64 `json:"numOfMappedVolumes"`

	// I/O of the applications on the SDC.
	UserDataReadBwc  Bwc `json:"userDataReadBwc"`
	UserDataWriteBwc Bwc `json:"userDataWriteBwc"`
}

// CapacityStatistics are the capacity readings that a system and a storage pool have in common.
type CapacityStatistics struct {
	MaxCapacityInKb               int64 `json:"maxCapacityInKb"`
	ThickCapacityInUseInKb        int64 `json:"thickCapacityInUseInKb"`
	ThinCapacityInUseInKb         int64 `json:"thinCapacityInUseInKb"`
	SnapCapacityInUseOccupiedInKb int64 `json:"snapCapacityInUseOccupiedInKb"`
	SpareCapacityInKb             int64 `json:"spareCapacityInKb"`
	CapacityLimitInKb             int64 `json:"capacityLimitInKb"`

	ProtectedCapacityInKb         int64 `json:"protectedCapacityInKb"`
	DegradedHealthyCapacityInKb   int64 `json:"degradedHealthyCapacityInKb"`
	DegradedFailedCapacityInKb    int64 `json:"degradedFailedCapacityInKb"`
	FailedCapacityInKb            int64 `json:"failedCapacityInKb"`
	UnreachableUnusedCapacityInKb int64 `json:"unreachableUnusedCapacityInKb"`
	InMaintenanceCapacityInKb     int64 `json:"inMaintenanceCapacityInKb"`

	CapacityInUseInKb                        int64 `json:"capacityInUseInKb"`
	CapacityAvailableForVolumeAllocationInKb int64 `json:"capacityAvailableForVolumeAllocationInKb"`
}

// Bwc counts the I/O operations of the last NumSeconds seconds, and the data that they moved.
type Bwc struct {
	NumOccurred     int64 `json:"numOccured"` // the API has this spelling
	NumSeconds      int64 `json:"numSeconds"`
	TotalWeightInKb int64 `json:"totalWeightInKb"`
}
