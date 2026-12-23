// SPDX-License-Identifier: GPL-3.0-or-later

package client

/*
The parts of the gateway API that Netdata does not use. This list is kept on purpose: it shows what else can be
collected. Source: VxFlex OS v3.x REST API Reference Guide, and https://github.com/dell/goscaleio (types/v1/types.go).

Requests:
  GET  /api/version
  GET  /api/types/{type}/instances
  GET  /api/instances/{type::id}
  GET  /api/instances/{type::id}/relationships/{relationship}
  POST /api/instances/{type::id}/action/{action}
  POST /api/types/{type}/instances/action/{action}

Object types:
  System, Sds, StoragePool, ProtectionDomain, Device, Volume, VTree, Sdc, User, FaultSet, RfcacheDevice, Alerts

Actions:
  querySelectedStatistics       all types except Alerts and User
  querySystemLimits             System
  queryDisconnectedSdss         Sds
  querySdsNetworkLatencyMeters  Sds
  queryFailedDevices            Device (gives unexpected results)

Relationships:
  Statistics                    all types except Alerts and User
  ProtectionDomain, Sdc, User   System
  StoragePool, FaultSet, Sds    ProtectionDomain
  RfcacheDevice                 Sds
  Device                        Sds, StoragePool
  Volume                        Sdc, StoragePool
  VTree                         StoragePool

Below are the statistics that querySelectedStatistics can also return for each object type. Bwc values are objects (see
the Bwc type). UserData*Bwc is the I/O of the SDCs, Secondary*Bwc the I/O for the second copy of the data, and Total*Bwc
the sum of all kinds of I/O. Version 3 of the API has no NumOfScsiInitiators in System.

System:
  ActiveBckRebuildCapacityInKb, ActiveFwdRebuildCapacityInKb, ActiveMovingCapacityInKb, ActiveMovingInBckRebuildJobs,
  ActiveMovingInFwdRebuildJobs, ActiveMovingInNormRebuildJobs, ActiveMovingInRebalanceJobs,
  ActiveMovingOutBckRebuildJobs, ActiveMovingOutFwdRebuildJobs, ActiveMovingOutNormRebuildJobs,
  ActiveMovingRebalanceJobs, ActiveNormRebuildCapacityInKb, ActiveRebalanceCapacityInKb, AtRestCapacityInKb,
  BackgroundScanCompareCount, BackgroundScannedInMB, BckRebuildCapacityInKb, DegradedFailedVacInKb,
  DegradedHealthyVacInKb, FailedVacInKb, FixedReadErrorCount, FwdRebuildCapacityInKb, InMaintenanceVacInKb,
  InUseVacInKb, MovingCapacityInKb, NormRebuildCapacityInKb, NumOfMappedToAllVolumes, NumOfScsiInitiators,
  PendingMovingCapacityInKb, PendingMovingInBckRebuildJobs, PendingMovingInFwdRebuildJobs,
  PendingMovingInNormRebuildJobs, PendingMovingInRebalanceJobs, PendingMovingOutBckRebuildJobs,
  PendingMovingOutFwdRebuildJobs, PendingMovingOutNormrebuildJobs, PendingMovingRebalanceJobs, PrimaryReadFromDevBwc,
  PrimaryReadFromRmcacheBwc, PrimaryVacInKb, ProtectedVacInKb, ProtectionDomainIds, RebalanceCapacityInKb,
  RebalancePerReceiveJobNetThrottlingInKbps, RebalanceWaitSendQLength, RebuildPerReceiveJobNetThrottlingInKbps,
  RebuildWaitSendQLength, RfacheReadHit, RfacheWriteHit, RfcacheAvgReadTime, RfcacheAvgWriteTime,
  RfcacheFdAvgReadTime, RfcacheFdAvgWriteTime, RfcacheFdCacheOverloaded, RfcacheFdInlightReads,
  RfcacheFdInlightWrites, RfcacheFdIoErrors, RfcacheFdMonitorErrorStuckIo, RfcacheFdReadTimeGreater1Min,
  RfcacheFdReadTimeGreater1Sec, RfcacheFdReadTimeGreater500Millis, RfcacheFdReadTimeGreater5Sec,
  RfcacheFdReadsReceived, RfcacheFdWriteTimeGreater1Min, RfcacheFdWriteTimeGreater1Sec,
  RfcacheFdWriteTimeGreater500Millis, RfcacheFdWriteTimeGreater5Sec, RfcacheFdWritesReceived, RfcacheIoErrors,
  RfcacheIosOutstanding, RfcacheIosSkipped, RfcachePooIosOutstanding, RfcachePoolCachePages, RfcachePoolEvictions,
  RfcachePoolInLowMemoryCondition, RfcachePoolIoTimeGreater1Min, RfcachePoolLockTimeGreater1Sec,
  RfcachePoolLowResourcesInitiatedPassthroughMode, RfcachePoolNumCacheDevs, RfcachePoolNumSrcDevs,
  RfcachePoolPagesInuse, RfcachePoolReadHit, RfcachePoolReadMiss, RfcachePoolReadPendingG10Millis,
  RfcachePoolReadPendingG1Millis, RfcachePoolReadPendingG1Sec, RfcachePoolReadPendingG500Micro,
  RfcachePoolReadsPending, RfcachePoolSize, RfcachePoolSourceIdMismatch, RfcachePoolSuspendedIos,
  RfcachePoolSuspendedPequestsRedundantSearchs, RfcachePoolWriteHit, RfcachePoolWriteMiss, RfcachePoolWritePending,
  RfcachePoolWritePendingG10Millis, RfcachePoolWritePendingG1Millis, RfcachePoolWritePendingG1Sec,
  RfcachePoolWritePendingG500Micro, RfcacheReadMiss, RfcacheReadsFromCache, RfcacheReadsPending, RfcacheReadsReceived,
  RfcacheReadsSkipped, RfcacheReadsSkippedAlignedSizeTooLarge, RfcacheReadsSkippedHeavyLoad,
  RfcacheReadsSkippedInternalError, RfcacheReadsSkippedLockIos, RfcacheReadsSkippedLowResources,
  RfcacheReadsSkippedMaxIoSize, RfcacheReadsSkippedStuckIo, RfcacheSkippedUnlinedWrite, RfcacheSourceDeviceReads,
  RfcacheSourceDeviceWrites, RfcacheWriteMiss, RfcacheWritePending, RfcacheWritesReceived,
  RfcacheWritesSkippedCacheMiss, RfcacheWritesSkippedHeavyLoad, RfcacheWritesSkippedInternalError,
  RfcacheWritesSkippedLowResources, RfcacheWritesSkippedMaxIoSize, RfcacheWritesSkippedStuckIo,
  RmPendingAllocatedInKb, Rmcache128kbEntryCount, Rmcache16kbEntryCount, Rmcache32kbEntryCount, Rmcache4kbEntryCount,
  Rmcache64kbEntryCount, Rmcache8kbEntryCount, RmcacheBigBlockEvictionCount, RmcacheBigBlockEvictionSizeCountInKb,
  RmcacheCurrNumOf128kbEntries, RmcacheCurrNumOf16kbEntries, RmcacheCurrNumOf32kbEntries, RmcacheCurrNumOf4kbEntries,
  RmcacheCurrNumOf64kbEntries, RmcacheCurrNumOf8kbEntries, RmcacheEntryEvictionCount,
  RmcacheEntryEvictionSizeCountInKb, RmcacheNoEvictionCount, RmcacheSizeInKb, RmcacheSizeInUseInKb,
  RmcacheSkipCountCacheAllBusy, RmcacheSkipCountLargeIo, RmcacheSkipCountUnaligned4kbIo, ScsiInitiatorIds, SdcIds,
  SecondaryReadBwc, SecondaryReadFromDevBwc, SecondaryReadFromRmcacheBwc, SecondaryVacInKb, SecondaryWriteBwc,
  SemiProtectedCapacityInKb, SemiProtectedVacInKb, SnapCapacityInUseInKb, ThinCapacityAllocatedInKb, TotalReadBwc,
  TotalWriteBwc, UnusedCapacityInKb, UserDataReadBwc, UserDataWriteBwc

Sdc:
  VolumeIds

StoragePool:
  ActiveBckRebuildCapacityInKb, ActiveFwdRebuildCapacityInKb, ActiveMovingCapacityInKb, ActiveMovingInBckRebuildJobs,
  ActiveMovingInFwdRebuildJobs, ActiveMovingInNormRebuildJobs, ActiveMovingInRebalanceJobs,
  ActiveMovingOutBckRebuildJobs, ActiveMovingOutFwdRebuildJobs, ActiveMovingOutNormRebuildJobs,
  ActiveMovingRebalanceJobs, ActiveNormRebuildCapacityInKb, ActiveRebalanceCapacityInKb, AtRestCapacityInKb,
  BackgroundScanCompareCount, BackgroundScannedInMB, BckRebuildCapacityInKb, BckRebuildReadBwc, BckRebuildWriteBwc,
  DegradedFailedVacInKb, DegradedHealthyVacInKb, DeviceIds, FailedVacInKb, FixedReadErrorCount,
  FwdRebuildCapacityInKb, FwdRebuildReadBwc, FwdRebuildWriteBwc, InMaintenanceVacInKb, InUseVacInKb,
  MovingCapacityInKb, NormRebuildCapacityInKb, NormRebuildReadBwc, NormRebuildWriteBwc, NumOfMappedToAllVolumes,
  NumOfThickBaseVolumes, NumOfThinBaseVolumes, NumOfUnmappedVolumes, NumOfVolumesInDeletion,
  PendingBckRebuildCapacityInKb, PendingFwdRebuildCapacityInKb, PendingMovingCapacityInKb,
  PendingMovingInBckRebuildJobs, PendingMovingInFwdRebuildJobs, PendingMovingInNormRebuildJobs,
  PendingMovingInRebalanceJobs, PendingMovingOutBckRebuildJobs, PendingMovingOutFwdRebuildJobs,
  PendingMovingOutNormrebuildJobs, PendingMovingRebalanceJobs, PendingNormRebuildCapacityInKb,
  PendingRebalanceCapacityInKb, PrimaryReadBwc, PrimaryReadFromDevBwc, PrimaryReadFromRmcacheBwc, PrimaryVacInKb,
  PrimaryWriteBwc, ProtectedVacInKb, RebalanceCapacityInKb, RebalanceReadBwc, RebalanceWriteBwc, RfacheReadHit,
  RfacheWriteHit, RfcacheAvgReadTime, RfcacheAvgWriteTime, RfcacheIoErrors, RfcacheIosOutstanding, RfcacheIosSkipped,
  RfcacheReadMiss, RfcacheReadsFromCache, RfcacheReadsPending, RfcacheReadsReceived, RfcacheReadsSkipped,
  RfcacheReadsSkippedAlignedSizeTooLarge, RfcacheReadsSkippedHeavyLoad, RfcacheReadsSkippedInternalError,
  RfcacheReadsSkippedLockIos, RfcacheReadsSkippedLowResources, RfcacheReadsSkippedMaxIoSize,
  RfcacheReadsSkippedStuckIo, RfcacheSkippedUnlinedWrite, RfcacheSourceDeviceReads, RfcacheSourceDeviceWrites,
  RfcacheWriteMiss, RfcacheWritePending, RfcacheWritesReceived, RfcacheWritesSkippedCacheMiss,
  RfcacheWritesSkippedHeavyLoad, RfcacheWritesSkippedInternalError, RfcacheWritesSkippedLowResources,
  RfcacheWritesSkippedMaxIoSize, RfcacheWritesSkippedStuckIo, RmPendingAllocatedInKb, SecondaryReadBwc,
  SecondaryReadFromDevBwc, SecondaryReadFromRmcacheBwc, SecondaryVacInKb, SecondaryWriteBwc,
  SemiProtectedCapacityInKb, SemiProtectedVacInKb, SnapCapacityInUseInKb, ThinCapacityAllocatedInKb, TotalReadBwc,
  TotalWriteBwc, UnusedCapacityInKb, UserDataReadBwc, UserDataWriteBwc, VolumeIds, VtreeIds

Device:
  ActiveMovingInBckRebuildJobs, ActiveMovingInFwdRebuildJobs, ActiveMovingInNormRebuildJobs,
  ActiveMovingInRebalanceJobs, ActiveMovingOutBckRebuildJobs, ActiveMovingOutFwdRebuildJobs,
  ActiveMovingOutNormRebuildJobs, ActiveMovingRebalanceJobs, AvgReadLatencyInMicrosec, AvgReadSizeInBytes,
  AvgWriteLatencyInMicrosec, AvgWriteSizeInBytes, BackgroundScanCompareCount, BackgroundScannedInMB,
  BckRebuildReadBwc, BckRebuildWriteBwc, CapacityInUseInKb, CapacityLimitInKb, DegradedFailedVacInKb,
  DegradedHealthyVacInKb, FailedVacInKb, FixedReadErrorCount, FwdRebuildReadBwc, FwdRebuildWriteBwc,
  InMaintenanceVacInKb, InUseVacInKb, MaxCapacityInKb, NormRebuildReadBwc, NormRebuildWriteBwc,
  PendingMovingInBckRebuildJobs, PendingMovingInFwdRebuildJobs, PendingMovingInNormRebuildJobs,
  PendingMovingInRebalanceJobs, PendingMovingOutBckRebuildJobs, PendingMovingOutFwdRebuildJobs,
  PendingMovingOutNormrebuildJobs, PendingMovingRebalanceJobs, PrimaryReadBwc, PrimaryReadFromDevBwc,
  PrimaryReadFromRmcacheBwc, PrimaryVacInKb, PrimaryWriteBwc, ProtectedVacInKb, RebalanceReadBwc, RebalanceWriteBwc,
  RfacheReadHit, RfacheWriteHit, RfcacheAvgReadTime, RfcacheAvgWriteTime, RfcacheIoErrors, RfcacheIosOutstanding,
  RfcacheIosSkipped, RfcacheReadMiss, RfcacheReadsFromCache, RfcacheReadsPending, RfcacheReadsReceived,
  RfcacheReadsSkipped, RfcacheReadsSkippedAlignedSizeTooLarge, RfcacheReadsSkippedHeavyLoad,
  RfcacheReadsSkippedInternalError, RfcacheReadsSkippedLockIos, RfcacheReadsSkippedLowResources,
  RfcacheReadsSkippedMaxIoSize, RfcacheReadsSkippedStuckIo, RfcacheSkippedUnlinedWrite, RfcacheSourceDeviceReads,
  RfcacheSourceDeviceWrites, RfcacheWriteMiss, RfcacheWritePending, RfcacheWritesReceived,
  RfcacheWritesSkippedCacheMiss, RfcacheWritesSkippedHeavyLoad, RfcacheWritesSkippedInternalError,
  RfcacheWritesSkippedLowResources, RfcacheWritesSkippedMaxIoSize, RfcacheWritesSkippedStuckIo,
  RmPendingAllocatedInKb, SecondaryReadBwc, SecondaryReadFromDevBwc, SecondaryReadFromRmcacheBwc, SecondaryVacInKb,
  SecondaryWriteBwc, SemiProtectedVacInKb, SnapCapacityInUseInKb, SnapCapacityInUseOccupiedInKb,
  ThickCapacityInUseInKb, ThinCapacityAllocatedInKb, ThinCapacityInUseInKb, TotalReadBwc, TotalWriteBwc,
  UnreachableUnusedCapacityInKb, UnusedCapacityInKb

FaultSet:
  ActiveMovingInBckRebuildJobs, ActiveMovingInFwdRebuildJobs, ActiveMovingInNormRebuildJobs,
  ActiveMovingInRebalanceJobs, ActiveMovingOutBckRebuildJobs, ActiveMovingOutFwdRebuildJobs,
  ActiveMovingOutNormRebuildJobs, ActiveMovingRebalanceJobs, BackgroundScanCompareCount, BackgroundScannedInMB,
  BckRebuildReadBwc, BckRebuildWriteBwc, CapacityInUseInKb, CapacityLimitInKb, DegradedFailedVacInKb,
  DegradedHealthyVacInKb, FailedVacInKb, FixedReadErrorCount, FwdRebuildReadBwc, FwdRebuildWriteBwc,
  InMaintenanceVacInKb, InUseVacInKb, MaxCapacityInKb, NormRebuildReadBwc, NormRebuildWriteBwc, NumOfSds,
  PendingMovingInBckRebuildJobs, PendingMovingInFwdRebuildJobs, PendingMovingInNormRebuildJobs,
  PendingMovingInRebalanceJobs, PendingMovingOutBckRebuildJobs, PendingMovingOutFwdRebuildJobs,
  PendingMovingOutNormrebuildJobs, PendingMovingRebalanceJobs, PrimaryReadBwc, PrimaryReadFromDevBwc,
  PrimaryReadFromRmcacheBwc, PrimaryVacInKb, PrimaryWriteBwc, ProtectedVacInKb,
  RebalancePerReceiveJobNetThrottlingInKbps, RebalanceReadBwc, RebalanceWaitSendQLength, RebalanceWriteBwc,
  RebuildPerReceiveJobNetThrottlingInKbps, RebuildWaitSendQLength, RfacheReadHit, RfacheWriteHit, RfcacheAvgReadTime,
  RfcacheAvgWriteTime, RfcacheFdAvgReadTime, RfcacheFdAvgWriteTime, RfcacheFdCacheOverloaded, RfcacheFdInlightReads,
  RfcacheFdInlightWrites, RfcacheFdIoErrors, RfcacheFdMonitorErrorStuckIo, RfcacheFdReadTimeGreater1Min,
  RfcacheFdReadTimeGreater1Sec, RfcacheFdReadTimeGreater500Millis, RfcacheFdReadTimeGreater5Sec,
  RfcacheFdReadsReceived, RfcacheFdWriteTimeGreater1Min, RfcacheFdWriteTimeGreater1Sec,
  RfcacheFdWriteTimeGreater500Millis, RfcacheFdWriteTimeGreater5Sec, RfcacheFdWritesReceived, RfcacheIoErrors,
  RfcacheIosOutstanding, RfcacheIosSkipped, RfcachePooIosOutstanding, RfcachePoolCachePages, RfcachePoolEvictions,
  RfcachePoolInLowMemoryCondition, RfcachePoolIoTimeGreater1Min, RfcachePoolLockTimeGreater1Sec,
  RfcachePoolLowResourcesInitiatedPassthroughMode, RfcachePoolNumCacheDevs, RfcachePoolNumSrcDevs,
  RfcachePoolPagesInuse, RfcachePoolReadHit, RfcachePoolReadMiss, RfcachePoolReadPendingG10Millis,
  RfcachePoolReadPendingG1Millis, RfcachePoolReadPendingG1Sec, RfcachePoolReadPendingG500Micro,
  RfcachePoolReadsPending, RfcachePoolSize, RfcachePoolSourceIdMismatch, RfcachePoolSuspendedIos,
  RfcachePoolSuspendedPequestsRedundantSearchs, RfcachePoolWriteHit, RfcachePoolWriteMiss, RfcachePoolWritePending,
  RfcachePoolWritePendingG10Millis, RfcachePoolWritePendingG1Millis, RfcachePoolWritePendingG1Sec,
  RfcachePoolWritePendingG500Micro, RfcacheReadMiss, RfcacheReadsFromCache, RfcacheReadsPending, RfcacheReadsReceived,
  RfcacheReadsSkipped, RfcacheReadsSkippedAlignedSizeTooLarge, RfcacheReadsSkippedHeavyLoad,
  RfcacheReadsSkippedInternalError, RfcacheReadsSkippedLockIos, RfcacheReadsSkippedLowResources,
  RfcacheReadsSkippedMaxIoSize, RfcacheReadsSkippedStuckIo, RfcacheSkippedUnlinedWrite, RfcacheSourceDeviceReads,
  RfcacheSourceDeviceWrites, RfcacheWriteMiss, RfcacheWritePending, RfcacheWritesReceived,
  RfcacheWritesSkippedCacheMiss, RfcacheWritesSkippedHeavyLoad, RfcacheWritesSkippedInternalError,
  RfcacheWritesSkippedLowResources, RfcacheWritesSkippedMaxIoSize, RfcacheWritesSkippedStuckIo,
  RmPendingAllocatedInKb, Rmcache128kbEntryCount, Rmcache16kbEntryCount, Rmcache32kbEntryCount, Rmcache4kbEntryCount,
  Rmcache64kbEntryCount, Rmcache8kbEntryCount, RmcacheBigBlockEvictionCount, RmcacheBigBlockEvictionSizeCountInKb,
  RmcacheCurrNumOf128kbEntries, RmcacheCurrNumOf16kbEntries, RmcacheCurrNumOf32kbEntries, RmcacheCurrNumOf4kbEntries,
  RmcacheCurrNumOf64kbEntries, RmcacheCurrNumOf8kbEntries, RmcacheEntryEvictionCount,
  RmcacheEntryEvictionSizeCountInKb, RmcacheNoEvictionCount, RmcacheSizeInKb, RmcacheSizeInUseInKb,
  RmcacheSkipCountCacheAllBusy, RmcacheSkipCountLargeIo, RmcacheSkipCountUnaligned4kbIo, SdsIds, SecondaryReadBwc,
  SecondaryReadFromDevBwc, SecondaryReadFromRmcacheBwc, SecondaryVacInKb, SecondaryWriteBwc, SemiProtectedVacInKb,
  SnapCapacityInUseInKb, SnapCapacityInUseOccupiedInKb, ThickCapacityInUseInKb, ThinCapacityAllocatedInKb,
  ThinCapacityInUseInKb, TotalReadBwc, TotalWriteBwc, UnreachableUnusedCapacityInKb, UnusedCapacityInKb

ProtectionDomain:
  ActiveBckRebuildCapacityInKb, ActiveFwdRebuildCapacityInKb, ActiveMovingCapacityInKb, ActiveMovingInBckRebuildJobs,
  ActiveMovingInFwdRebuildJobs, ActiveMovingInNormRebuildJobs, ActiveMovingInRebalanceJobs,
  ActiveMovingOutBckRebuildJobs, ActiveMovingOutFwdRebuildJobs, ActiveMovingOutNormRebuildJobs,
  ActiveMovingRebalanceJobs, ActiveNormRebuildCapacityInKb, ActiveRebalanceCapacityInKb, AtRestCapacityInKb,
  BackgroundScanCompareCount, BackgroundScannedInMB, BckRebuildCapacityInKb, BckRebuildReadBwc, BckRebuildWriteBwc,
  CapacityAvailableForVolumeAllocationInKb, CapacityInUseInKb, CapacityLimitInKb, DegradedFailedCapacityInKb,
  DegradedFailedVacInKb, DegradedHealthyCapacityInKb, DegradedHealthyVacInKb, FailedCapacityInKb, FailedVacInKb,
  FaultSetIds, FixedReadErrorCount, FwdRebuildCapacityInKb, FwdRebuildReadBwc, FwdRebuildWriteBwc,
  InMaintenanceCapacityInKb, InMaintenanceVacInKb, InUseVacInKb, MaxCapacityInKb, MovingCapacityInKb,
  NormRebuildCapacityInKb, NormRebuildReadBwc, NormRebuildWriteBwc, NumOfFaultSets, NumOfMappedToAllVolumes, NumOfSds,
  NumOfSnapshots, NumOfStoragePools, NumOfThickBaseVolumes, NumOfThinBaseVolumes, NumOfUnmappedVolumes,
  NumOfVolumesInDeletion, PendingBckRebuildCapacityInKb, PendingFwdRebuildCapacityInKb, PendingMovingCapacityInKb,
  PendingMovingInBckRebuildJobs, PendingMovingInFwdRebuildJobs, PendingMovingInNormRebuildJobs,
  PendingMovingInRebalanceJobs, PendingMovingOutBckRebuildJobs, PendingMovingOutFwdRebuildJobs,
  PendingMovingOutNormrebuildJobs, PendingMovingRebalanceJobs, PendingNormRebuildCapacityInKb,
  PendingRebalanceCapacityInKb, PrimaryReadBwc, PrimaryReadFromDevBwc, PrimaryReadFromRmcacheBwc, PrimaryVacInKb,
  PrimaryWriteBwc, ProtectedCapacityInKb, ProtectedVacInKb, RebalanceCapacityInKb,
  RebalancePerReceiveJobNetThrottlingInKbps, RebalanceReadBwc, RebalanceWaitSendQLength, RebalanceWriteBwc,
  RebuildPerReceiveJobNetThrottlingInKbps, RebuildWaitSendQLength, RfacheReadHit, RfacheWriteHit, RfcacheAvgReadTime,
  RfcacheAvgWriteTime, RfcacheFdAvgReadTime, RfcacheFdAvgWriteTime, RfcacheFdCacheOverloaded, RfcacheFdInlightReads,
  RfcacheFdInlightWrites, RfcacheFdIoErrors, RfcacheFdMonitorErrorStuckIo, RfcacheFdReadTimeGreater1Min,
  RfcacheFdReadTimeGreater1Sec, RfcacheFdReadTimeGreater500Millis, RfcacheFdReadTimeGreater5Sec,
  RfcacheFdReadsReceived, RfcacheFdWriteTimeGreater1Min, RfcacheFdWriteTimeGreater1Sec,
  RfcacheFdWriteTimeGreater500Millis, RfcacheFdWriteTimeGreater5Sec, RfcacheFdWritesReceived, RfcacheIoErrors,
  RfcacheIosOutstanding, RfcacheIosSkipped, RfcachePooIosOutstanding, RfcachePoolCachePages, RfcachePoolEvictions,
  RfcachePoolInLowMemoryCondition, RfcachePoolIoTimeGreater1Min, RfcachePoolLockTimeGreater1Sec,
  RfcachePoolLowResourcesInitiatedPassthroughMode, RfcachePoolNumCacheDevs, RfcachePoolNumSrcDevs,
  RfcachePoolPagesInuse, RfcachePoolReadHit, RfcachePoolReadMiss, RfcachePoolReadPendingG10Millis,
  RfcachePoolReadPendingG1Millis, RfcachePoolReadPendingG1Sec, RfcachePoolReadPendingG500Micro,
  RfcachePoolReadsPending, RfcachePoolSize, RfcachePoolSourceIdMismatch, RfcachePoolSuspendedIos,
  RfcachePoolSuspendedPequestsRedundantSearchs, RfcachePoolWriteHit, RfcachePoolWriteMiss, RfcachePoolWritePending,
  RfcachePoolWritePendingG10Millis, RfcachePoolWritePendingG1Millis, RfcachePoolWritePendingG1Sec,
  RfcachePoolWritePendingG500Micro, RfcacheReadMiss, RfcacheReadsFromCache, RfcacheReadsPending, RfcacheReadsReceived,
  RfcacheReadsSkipped, RfcacheReadsSkippedAlignedSizeTooLarge, RfcacheReadsSkippedHeavyLoad,
  RfcacheReadsSkippedInternalError, RfcacheReadsSkippedLockIos, RfcacheReadsSkippedLowResources,
  RfcacheReadsSkippedMaxIoSize, RfcacheReadsSkippedStuckIo, RfcacheSkippedUnlinedWrite, RfcacheSourceDeviceReads,
  RfcacheSourceDeviceWrites, RfcacheWriteMiss, RfcacheWritePending, RfcacheWritesReceived,
  RfcacheWritesSkippedCacheMiss, RfcacheWritesSkippedHeavyLoad, RfcacheWritesSkippedInternalError,
  RfcacheWritesSkippedLowResources, RfcacheWritesSkippedMaxIoSize, RfcacheWritesSkippedStuckIo,
  RmPendingAllocatedInKb, Rmcache128kbEntryCount, Rmcache16kbEntryCount, Rmcache32kbEntryCount, Rmcache4kbEntryCount,
  Rmcache64kbEntryCount, Rmcache8kbEntryCount, RmcacheBigBlockEvictionCount, RmcacheBigBlockEvictionSizeCountInKb,
  RmcacheCurrNumOf128kbEntries, RmcacheCurrNumOf16kbEntries, RmcacheCurrNumOf32kbEntries, RmcacheCurrNumOf4kbEntries,
  RmcacheCurrNumOf64kbEntries, RmcacheCurrNumOf8kbEntries, RmcacheEntryEvictionCount,
  RmcacheEntryEvictionSizeCountInKb, RmcacheNoEvictionCount, RmcacheSizeInKb, RmcacheSizeInUseInKb,
  RmcacheSkipCountCacheAllBusy, RmcacheSkipCountLargeIo, RmcacheSkipCountUnaligned4kbIo, SdsIds, SecondaryReadBwc,
  SecondaryReadFromDevBwc, SecondaryReadFromRmcacheBwc, SecondaryVacInKb, SecondaryWriteBwc,
  SemiProtectedCapacityInKb, SemiProtectedVacInKb, SnapCapacityInUseInKb, SnapCapacityInUseOccupiedInKb,
  SpareCapacityInKb, StoragePoolIds, ThickCapacityInUseInKb, ThinCapacityAllocatedInKb, ThinCapacityInUseInKb,
  TotalReadBwc, TotalWriteBwc, UnreachableUnusedCapacityInKb, UnusedCapacityInKb, UserDataReadBwc, UserDataWriteBwc

RfcacheDevice:
  RfcacheFdAvgReadTime, RfcacheFdAvgWriteTime, RfcacheFdCacheOverloaded, RfcacheFdInlightReads,
  RfcacheFdInlightWrites, RfcacheFdIoErrors, RfcacheFdMonitorErrorStuckIo, RfcacheFdReadTimeGreater1Min,
  RfcacheFdReadTimeGreater1Sec, RfcacheFdReadTimeGreater500Millis, RfcacheFdReadTimeGreater5Sec,
  RfcacheFdReadsReceived, RfcacheFdWriteTimeGreater1Min, RfcacheFdWriteTimeGreater1Sec,
  RfcacheFdWriteTimeGreater500Millis, RfcacheFdWriteTimeGreater5Sec, RfcacheFdWritesReceived

Sds:
  ActiveMovingInBckRebuildJobs, ActiveMovingInFwdRebuildJobs, ActiveMovingInNormRebuildJobs,
  ActiveMovingInRebalanceJobs, ActiveMovingOutBckRebuildJobs, ActiveMovingOutFwdRebuildJobs,
  ActiveMovingOutNormRebuildJobs, ActiveMovingRebalanceJobs, BackgroundScanCompareCount, BackgroundScannedInMB,
  BckRebuildReadBwc, BckRebuildWriteBwc, CapacityInUseInKb, CapacityLimitInKb, DegradedFailedVacInKb,
  DegradedHealthyVacInKb, DeviceIds, FailedVacInKb, FixedReadErrorCount, FwdRebuildReadBwc, FwdRebuildWriteBwc,
  InMaintenanceVacInKb, InUseVacInKb, MaxCapacityInKb, NormRebuildReadBwc, NormRebuildWriteBwc, NumOfDevices,
  NumOfRfcacheDevices, PendingMovingInBckRebuildJobs, PendingMovingInFwdRebuildJobs, PendingMovingInNormRebuildJobs,
  PendingMovingInRebalanceJobs, PendingMovingOutBckRebuildJobs, PendingMovingOutFwdRebuildJobs,
  PendingMovingOutNormrebuildJobs, PendingMovingRebalanceJobs, PrimaryReadBwc, PrimaryReadFromDevBwc,
  PrimaryReadFromRmcacheBwc, PrimaryVacInKb, PrimaryWriteBwc, ProtectedVacInKb,
  RebalancePerReceiveJobNetThrottlingInKbps, RebalanceReadBwc, RebalanceWaitSendQLength, RebalanceWriteBwc,
  RebuildPerReceiveJobNetThrottlingInKbps, RebuildWaitSendQLength, RfacheReadHit, RfacheWriteHit, RfcacheAvgReadTime,
  RfcacheAvgWriteTime, RfcacheDeviceIds, RfcacheFdAvgReadTime, RfcacheFdAvgWriteTime, RfcacheFdCacheOverloaded,
  RfcacheFdInlightReads, RfcacheFdInlightWrites, RfcacheFdIoErrors, RfcacheFdMonitorErrorStuckIo,
  RfcacheFdReadTimeGreater1Min, RfcacheFdReadTimeGreater1Sec, RfcacheFdReadTimeGreater500Millis,
  RfcacheFdReadTimeGreater5Sec, RfcacheFdReadsReceived, RfcacheFdWriteTimeGreater1Min, RfcacheFdWriteTimeGreater1Sec,
  RfcacheFdWriteTimeGreater500Millis, RfcacheFdWriteTimeGreater5Sec, RfcacheFdWritesReceived, RfcacheIoErrors,
  RfcacheIosOutstanding, RfcacheIosSkipped, RfcachePooIosOutstanding, RfcachePoolCachePages, RfcachePoolContinuosMem,
  RfcachePoolEvictions, RfcachePoolInLowMemoryCondition, RfcachePoolIoTimeGreater1Min, RfcachePoolLockTimeGreater1Sec,
  RfcachePoolLowResourcesInitiatedPassthroughMode, RfcachePoolMaxIoSize, RfcachePoolNumCacheDevs,
  RfcachePoolNumOfDriverTheads, RfcachePoolNumSrcDevs, RfcachePoolOpmode, RfcachePoolPageSize, RfcachePoolPagesInuse,
  RfcachePoolReadHit, RfcachePoolReadMiss, RfcachePoolReadPendingG10Millis, RfcachePoolReadPendingG1Millis,
  RfcachePoolReadPendingG1Sec, RfcachePoolReadPendingG500Micro, RfcachePoolReadsPending, RfcachePoolSize,
  RfcachePoolSourceIdMismatch, RfcachePoolSuspendedIos, RfcachePoolSuspendedIosMax,
  RfcachePoolSuspendedPequestsRedundantSearchs, RfcachePoolWriteHit, RfcachePoolWriteMiss, RfcachePoolWritePending,
  RfcachePoolWritePendingG10Millis, RfcachePoolWritePendingG1Millis, RfcachePoolWritePendingG1Sec,
  RfcachePoolWritePendingG500Micro, RfcacheReadMiss, RfcacheReadsFromCache, RfcacheReadsPending, RfcacheReadsReceived,
  RfcacheReadsSkipped, RfcacheReadsSkippedAlignedSizeTooLarge, RfcacheReadsSkippedHeavyLoad,
  RfcacheReadsSkippedInternalError, RfcacheReadsSkippedLockIos, RfcacheReadsSkippedLowResources,
  RfcacheReadsSkippedMaxIoSize, RfcacheReadsSkippedStuckIo, RfcacheSkippedUnlinedWrite, RfcacheSourceDeviceReads,
  RfcacheSourceDeviceWrites, RfcacheWriteMiss, RfcacheWritePending, RfcacheWritesReceived,
  RfcacheWritesSkippedCacheMiss, RfcacheWritesSkippedHeavyLoad, RfcacheWritesSkippedInternalError,
  RfcacheWritesSkippedLowResources, RfcacheWritesSkippedMaxIoSize, RfcacheWritesSkippedStuckIo,
  RmPendingAllocatedInKb, Rmcache128kbEntryCount, Rmcache16kbEntryCount, Rmcache32kbEntryCount, Rmcache4kbEntryCount,
  Rmcache64kbEntryCount, Rmcache8kbEntryCount, RmcacheBigBlockEvictionCount, RmcacheBigBlockEvictionSizeCountInKb,
  RmcacheCurrNumOf128kbEntries, RmcacheCurrNumOf16kbEntries, RmcacheCurrNumOf32kbEntries, RmcacheCurrNumOf4kbEntries,
  RmcacheCurrNumOf64kbEntries, RmcacheCurrNumOf8kbEntries, RmcacheEntryEvictionCount,
  RmcacheEntryEvictionSizeCountInKb, RmcacheNoEvictionCount, RmcacheSizeInKb, RmcacheSizeInUseInKb,
  RmcacheSkipCountCacheAllBusy, RmcacheSkipCountLargeIo, RmcacheSkipCountUnaligned4kbIo, SecondaryReadBwc,
  SecondaryReadFromDevBwc, SecondaryReadFromRmcacheBwc, SecondaryVacInKb, SecondaryWriteBwc, SemiProtectedVacInKb,
  SnapCapacityInUseInKb, SnapCapacityInUseOccupiedInKb, ThickCapacityInUseInKb, ThinCapacityAllocatedInKb,
  ThinCapacityInUseInKb, TotalReadBwc, TotalWriteBwc, UnreachableUnusedCapacityInKb, UnusedCapacityInKb

Volume:
  ChildVolumeIds, DescendantVolumeIds, MappedSdcIds, NumOfChildVolumes, NumOfDescendantVolumes,
  NumOfMappedScsiInitiators, NumOfMappedSdcs, UserDataReadBwc, UserDataWriteBwc

VTree:
  BaseNetCapacityInUseInKb, NetCapacityInUseInKb, NumOfVolumes, SnapNetCapacityInUseInKb, TrimmedCapacityInKb,
  VolumeIds
*/
