// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// writeMetrics writes this cycle's observations into the metric store. A family is written only when this cycle
// observed it; its charts follow from what is written.
func (c *Collector) writeMetrics() {
	c.writeServerMetrics()
	for _, m := range c.mx.dbs {
		c.writeDatabaseMetrics(m)
	}
	for _, m := range c.mx.tables {
		c.writeTableMetrics(m)
	}
	for _, m := range c.mx.indexes {
		c.writeIndexMetrics(m)
	}
	for _, m := range c.mx.replApps {
		c.writeReplAppMetrics(m)
	}
	for _, m := range c.mx.replSlots {
		c.writeReplSlotMetrics(m)
	}
	c.writeStatementMetrics()
}

// writeStatementMetrics writes the values of the last pg_stat_statements window at every update interval until
// the next snapshot replaces them.
func (c *Collector) writeStatementMetrics() {
	s, si := &c.stmts, c.stmtInst
	if s.serverOn {
		si.server.ObservePoint(metrix.MeasureSetPoint{Values: s.server[:]})
	}
	if s.entriesOn {
		si.entries.ObservePoint(metrix.MeasureSetPoint{Values: s.entries[:]})
	}
	if s.deallocOn {
		si.dealloc.ObservePoint(metrix.MeasureSetPoint{Values: s.dealloc[:]})
	}
	for key, st := range s.selected {
		if st.inst == nil {
			st.inst = newSelectedStatementInstrument(c.meter, key, st)
		}
		st.inst.ObservePoint(metrix.MeasureSetPoint{Values: st.values[:]})
	}
}

func (c *Collector) writeServerMetrics() {
	si, mx := c.serverInst, &c.mx.serverMetrics

	si.connUsed.Observe(float64(mx.connUsed))
	if mx.maxConnections > 0 {
		si.connAvailable.Observe(float64(mx.maxConnections - mx.connUsed))
		si.connUtilization.Observe(float64(calcPercentage(mx.connUsed, mx.maxConnections)))
	}
	si.connStateActive.Observe(float64(mx.connStateActive))
	si.connStateIdle.Observe(float64(mx.connStateIdle))
	si.connStateIdleInTrans.Observe(float64(mx.connStateIdleInTrans))
	si.connStateIdleInTransAborted.Observe(float64(mx.connStateIdleInTransAborted))
	si.connStateFastpathFunctionCall.Observe(float64(mx.connStateFastpathFunctionCall))
	si.connStateDisabled.Observe(float64(mx.connStateDisabled))

	// pg_stat_activity has 'backend_type' since PostgreSQL 10.
	if c.server.version >= pgVersion10 {
		si.xactTimeHist.ObservePoint(mx.xactTimeHist.point)
		si.queryTimeHist.ObservePoint(mx.queryTimeHist.point)
		writeActiveSessions(&si.activeSessions, &mx.activeSessions)
	}

	si.uptime.Observe(float64(mx.uptime))
	si.checkpointsTimed.ObserveTotal(float64(mx.checkpointsTimed))
	si.checkpointsReq.ObserveTotal(float64(mx.checkpointsReq))
	si.checkpointWriteTime.ObserveTotal(float64(mx.checkpointWriteTime))
	si.checkpointSyncTime.ObserveTotal(float64(mx.checkpointSyncTime))
	si.buffersCheckpoint.ObserveTotal(float64(mx.buffersCheckpoint))
	si.buffersClean.ObserveTotal(float64(mx.buffersClean))
	si.maxwrittenClean.ObserveTotal(float64(mx.maxwrittenClean))
	si.buffersBackend.ObserveTotal(float64(mx.buffersBackend))
	si.buffersBackendFsync.ObserveTotal(float64(mx.buffersBackendFsync))
	si.buffersAlloc.ObserveTotal(float64(mx.buffersAlloc))
	si.oldestXID.Observe(float64(mx.oldestXID))
	si.percentTowardsWraparound.Observe(float64(mx.percentTowardsWraparound))
	si.percentTowardsEmergencyAutovacuum.Observe(float64(mx.percentTowardsEmergencyAutovacuum))
	si.walWrites.ObserveTotal(float64(mx.walWrites))

	// The WAL directory listings need superuser.
	if c.isSuperUser() {
		si.walRecycledFiles.Observe(float64(mx.walRecycledFiles))
		si.walWrittenFiles.Observe(float64(mx.walWrittenFiles))
		si.walArchiveFilesReady.Observe(float64(mx.walArchiveFilesReady))
		si.walArchiveFilesDone.Observe(float64(mx.walArchiveFilesDone))
	}

	relkindCounts := [len(catalogRelkinds)]int64{
		mx.relkindOrdinaryTable, mx.relkindIndex, mx.relkindSequence, mx.relkindTOASTTable, mx.relkindView,
		mx.relkindMatView, mx.relkindCompositeType, mx.relkindForeignTable, mx.relkindPartitionedTable,
		mx.relkindPartitionedIndex,
	}
	relkindSizes := [len(catalogRelkinds)]int64{
		mx.relkindOrdinaryTableSize, mx.relkindIndexSize, mx.relkindSequenceSize, mx.relkindTOASTTableSize,
		mx.relkindViewSize, mx.relkindMatViewSize, mx.relkindCompositeTypeSize, mx.relkindForeignTableSize,
		mx.relkindPartitionedTableSize, mx.relkindPartitionedIndexSize,
	}
	for i := range catalogRelkinds {
		si.relkindCount[i].Observe(float64(relkindCounts[i]))
		si.relkindSize[i].Observe(float64(relkindSizes[i]))
	}

	si.autovacuumAnalyze.Observe(float64(mx.autovacuumWorkersAnalyze))
	si.autovacuumVacuumAnalyze.Observe(float64(mx.autovacuumWorkersVacuumAnalyze))
	si.autovacuumVacuum.Observe(float64(mx.autovacuumWorkersVacuum))
	si.autovacuumVacuumFreeze.Observe(float64(mx.autovacuumWorkersVacuumFreeze))
	si.autovacuumBrinSummarize.Observe(float64(mx.autovacuumWorkersBrinSummarize))

	var locksHeld int64
	for _, m := range c.mx.dbs {
		locksHeld += m.accessShareLockHeld + m.rowShareLockHeld +
			m.rowExclusiveLockHeld + m.shareUpdateExclusiveLockHeld +
			m.shareLockHeld + m.shareRowExclusiveLockHeld +
			m.exclusiveLockHeld + m.accessExclusiveLockHeld
	}
	si.databasesCount.Observe(float64(len(c.mx.dbs)))
	si.locksUtilization.Observe(float64(calcPercentage(locksHeld, mx.maxLocksHeld)))
}

// writeActiveSessions writes every wait class, 0 when no session waits on it.
func writeActiveSessions(gauges *[waitClassCount]metrix.SnapshotGauge, counts *[waitClassCount]int64) {
	for i, n := range counts {
		gauges[i].Observe(float64(n))
	}
}

func (c *Collector) writeDatabaseMetrics(m *dbMetrics) {
	if m.inst == nil {
		m.inst = newDBInstruments(c.meter, m.name)
	}
	di := m.inst

	di.numBackends.Observe(float64(m.numBackends))
	if m.datConnLimit <= 0 {
		di.numBackendsUtilization.Observe(float64(calcPercentage(m.numBackends, c.mx.maxConnections)))
	} else {
		di.numBackendsUtilization.Observe(float64(calcPercentage(m.numBackends, m.datConnLimit)))
	}
	di.xactCommit.ObserveTotal(float64(m.xactCommit.last))
	di.xactRollback.ObserveTotal(float64(m.xactRollback.last))
	di.xactCommitPerc.Observe(m.xactCommitPerc)
	di.xactRollbackPerc.Observe(m.xactRollbackPerc)
	m.ratioSent = true
	di.blksRead.ObserveTotal(float64(m.blksRead.last))
	di.blksHit.ObserveTotal(float64(m.blksHit.last))
	di.blksReadPerc.Observe(float64(m.blksReadPerc))
	di.tupReturned.ObserveTotal(float64(m.tupReturned.last))
	di.tupFetched.ObserveTotal(float64(m.tupFetched.last))
	di.tupFetchedPerc.Observe(float64(m.tupFetchedPerc))
	di.tupInserted.ObserveTotal(float64(m.tupInserted))
	di.tupUpdated.ObserveTotal(float64(m.tupUpdated))
	di.tupDeleted.ObserveTotal(float64(m.tupDeleted))
	if m.size != nil {
		di.size.Observe(float64(*m.size))
	}
	di.tempFiles.ObserveTotal(float64(m.tempFiles))
	di.tempBytes.ObserveTotal(float64(m.tempBytes))
	di.deadlocks.ObserveTotal(float64(m.deadlocks))

	// Recovery conflicts happen only on a standby.
	if c.isInRecovery() {
		di.conflicts.ObserveTotal(float64(m.conflicts))
		di.conflTablespace.ObserveTotal(float64(m.conflTablespace))
		di.conflLock.ObserveTotal(float64(m.conflLock))
		di.conflSnapshot.ObserveTotal(float64(m.conflSnapshot))
		di.conflBufferpin.ObserveTotal(float64(m.conflBufferpin))
		di.conflDeadlock.ObserveTotal(float64(m.conflDeadlock))
	}

	held := [len(lockModes)]int64{
		m.accessShareLockHeld, m.rowShareLockHeld, m.rowExclusiveLockHeld, m.shareUpdateExclusiveLockHeld,
		m.shareLockHeld, m.shareRowExclusiveLockHeld, m.exclusiveLockHeld, m.accessExclusiveLockHeld,
	}
	awaited := [len(lockModes)]int64{
		m.accessShareLockAwaited, m.rowShareLockAwaited, m.rowExclusiveLockAwaited, m.shareUpdateExclusiveLockAwaited,
		m.shareLockAwaited, m.shareRowExclusiveLockAwaited, m.exclusiveLockAwaited, m.accessExclusiveLockAwaited,
	}
	for i := range lockModes {
		di.locksHeld[i].Observe(float64(held[i]))
		di.locksAwaited[i].Observe(float64(awaited[i]))
	}

	if c.server.version >= pgVersion10 {
		writeActiveSessions(&di.activeSessions, &m.activeSessions)
	}
}

func (c *Collector) writeTableMetrics(m *tableMetrics) {
	if !m.updated && !m.ioUpdated {
		return
	}
	if m.inst == nil || m.inst.parentName != m.parentName {
		m.inst = newTableInstruments(c.meter, m)
	}
	ti := m.inst

	if m.updated {
		ti.seqScan.ObserveTotal(float64(m.seqScan))
		ti.seqTupRead.ObserveTotal(float64(m.seqTupRead))
		ti.idxScan.ObserveTotal(float64(m.idxScan))
		ti.idxTupFetch.ObserveTotal(float64(m.idxTupFetch))
		ti.nLiveTup.Observe(float64(m.nLiveTup))
		ti.nDeadTup.Observe(float64(m.nDeadTup))
		ti.nDeadTupPerc.Observe(float64(calcPercentage(m.nDeadTup, m.nDeadTup+m.nLiveTup)))
		ti.nTupIns.ObserveTotal(float64(m.nTupIns))
		ti.nTupUpd.ObserveTotal(float64(m.nTupUpd.last))
		ti.nTupDel.ObserveTotal(float64(m.nTupDel))
		ti.nTupHotUpd.ObserveTotal(float64(m.nTupHotUpd.last))
		if m.nTupHotUpdPerc.ok {
			ti.nTupHotUpdPerc.Observe(float64(m.nTupHotUpdPerc.value))
		}
		// -1: the table was never vacuumed or analyzed that way.
		if m.lastAutoVacuumAgo != -1 {
			ti.lastAutoVacuumAgo.Observe(float64(m.lastAutoVacuumAgo))
		}
		if m.lastVacuumAgo != -1 {
			ti.lastVacuumAgo.Observe(float64(m.lastVacuumAgo))
		}
		if m.lastAutoAnalyzeAgo != -1 {
			ti.lastAutoAnalyzeAgo.Observe(float64(m.lastAutoAnalyzeAgo))
		}
		if m.lastAnalyzeAgo != -1 {
			ti.lastAnalyzeAgo.Observe(float64(m.lastAnalyzeAgo))
		}
		ti.totalSize.Observe(float64(m.totalSize))
		if m.bloatValid && m.bloatSize != nil && m.bloatSizePerc != nil {
			ti.bloatSize.Observe(float64(*m.bloatSize))
			ti.bloatSizePerc.Observe(float64(*m.bloatSizePerc))
		}
		if m.nullValid && m.nullColumns != nil {
			ti.nullColumns.Observe(float64(*m.nullColumns))
		}
	}

	if m.ioUpdated {
		writeTableIOPair(ti.heap, m.heapBlksRead, m.heapBlksHit, m.heapBlksReadPerc)
		writeTableIOPair(ti.idx, m.idxBlksRead, m.idxBlksHit, m.idxBlksReadPerc)
		writeTableIOPair(ti.toast, m.toastBlksRead, m.toastBlksHit, m.toastBlksReadPerc)
		writeTableIOPair(ti.tidx, m.tidxBlksRead, m.tidxBlksHit, m.tidxBlksReadPerc)
	}
}

// writeTableIOPair writes a pair only when both values are known (-1 marks an unknown value).
func writeTableIOPair(inst tableIOInstruments, read, hit incDelta, perc derivedPerc) {
	if read.last < 0 || hit.last < 0 {
		return
	}
	inst.read.ObserveTotal(float64(read.last))
	inst.hit.ObserveTotal(float64(hit.last))
	if perc.ok {
		inst.readPerc.Observe(float64(perc.value))
	}
}

func (c *Collector) writeIndexMetrics(m *indexMetrics) {
	if !m.updated {
		return
	}
	if m.inst == nil || m.inst.parentTable != m.parentTable {
		m.inst = newIndexInstruments(c.meter, m)
	}
	ii := m.inst

	ii.size.Observe(float64(m.size))
	if m.bloatValid && m.bloatSize != nil && m.bloatSizePerc != nil {
		ii.bloatSize.Observe(float64(*m.bloatSize))
		ii.bloatSizePerc.Observe(float64(*m.bloatSizePerc))
	}
	if m.idxScan+m.idxTupRead+m.idxTupFetch > 0 {
		ii.usageStatus.Enable(indexUsageUsed)
	} else {
		ii.usageStatus.Enable(indexUsageUnused)
	}
}

func (c *Collector) writeReplAppMetrics(m *replStandbyAppMetrics) {
	if m.inst == nil {
		m.inst = newReplAppInstruments(c.meter, m.name)
	}
	ri := m.inst

	ri.walSentDelta.Observe(float64(m.walSentDelta))
	ri.walWriteDelta.Observe(float64(m.walWriteDelta))
	ri.walFlushDelta.Observe(float64(m.walFlushDelta))
	ri.walReplayDelta.Observe(float64(m.walReplayDelta))
	ri.walWriteLag.Observe(float64(m.walWriteLag))
	ri.walFlushLag.Observe(float64(m.walFlushLag))
	ri.walReplayLag.Observe(float64(m.walReplayLag))
}

func (c *Collector) writeReplSlotMetrics(m *replSlotMetrics) {
	if m.inst == nil {
		m.inst = newReplSlotInstruments(c.meter, m.name)
	}
	m.inst.walKeep.Observe(float64(m.walKeep))
	m.inst.files.Observe(float64(m.files))
}
