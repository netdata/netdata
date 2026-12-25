// SPDX-License-Identifier: GPL-3.0-or-later

package client

import "slices"

type (
	selectedStatisticsQuery struct {
		List []selectedObject `json:"selectedStatisticsList"`
	}
	selectedObject struct {
		Type       string   `json:"type"`
		AllIDs     []string `json:"allIds,omitzero"` // an empty list selects all objects; a system has no such field
		Properties []string `json:"properties"`
	}
)

// statisticsQuery requests exactly the properties that SelectedStatistics decodes. See api_reference.go for the others.
var statisticsQuery = selectedStatisticsQuery{
	List: []selectedObject{
		{
			Type: "System",
			Properties: slices.Concat(capacityProperties, []string{
				"numOfDevices",
				"numOfFaultSets",
				"numOfProtectionDomains",
				"numOfRfcacheDevices",
				"numOfSdc",
				"numOfSds",
				"numOfSnapshots",
				"numOfStoragePools",
				"numOfVolumes",
				"numOfVtrees",
				"numOfThickBaseVolumes",
				"numOfThinBaseVolumes",
				"numOfUnmappedVolumes",

				"rebalanceReadBwc",
				"rebalanceWriteBwc",
				"pendingRebalanceCapacityInKb",

				"pendingNormRebuildCapacityInKb",
				"pendingBckRebuildCapacityInKb",
				"pendingFwdRebuildCapacityInKb",
				"normRebuildReadBwc",
				"normRebuildWriteBwc",
				"bckRebuildReadBwc",
				"bckRebuildWriteBwc",
				"fwdRebuildReadBwc",
				"fwdRebuildWriteBwc",

				"primaryReadBwc",
				"primaryWriteBwc",
			}),
		},
		{
			Type:   "StoragePool",
			AllIDs: []string{},
			Properties: slices.Concat(capacityProperties, []string{
				"numOfDevices",
				"numOfVolumes",
				"numOfVtrees",
				"numOfSnapshots",
			}),
		},
		{
			Type:   "Sdc",
			AllIDs: []string{},
			Properties: []string{
				"userDataReadBwc",
				"userDataWriteBwc",

				"numOfMappedVolumes",
			},
		},
	},
}

var capacityProperties = []string{
	"maxCapacityInKb",
	"thickCapacityInUseInKb",
	"thinCapacityInUseInKb",
	"snapCapacityInUseOccupiedInKb",
	"spareCapacityInKb",
	"capacityLimitInKb",

	"protectedCapacityInKb",
	"degradedHealthyCapacityInKb",
	"degradedFailedCapacityInKb",
	"failedCapacityInKb",
	"unreachableUnusedCapacityInKb",
	"inMaintenanceCapacityInKb",

	"capacityInUseInKb",
	"capacityAvailableForVolumeAllocationInKb",
}
