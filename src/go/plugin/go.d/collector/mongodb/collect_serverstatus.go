// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *mongoMetrics) observeServer(s *documentServerStatus) {
	ops := s.OpCounters
	m.inserts.ObserveTotal(float64(ops.Insert))
	m.queries.ObserveTotal(float64(ops.Query))
	m.updates.ObserveTotal(float64(ops.Update))
	m.deletes.ObserveTotal(float64(ops.Delete))
	m.getMore.ObserveTotal(float64(ops.GetMore))
	m.commands.ObserveTotal(float64(ops.Command))

	docs := s.Metrics.Document
	m.inserted.ObserveTotal(float64(docs.Inserted))
	m.deleted.ObserveTotal(float64(docs.Deleted))
	m.returned.ObserveTotal(float64(docs.Returned))
	m.updated.ObserveTotal(float64(docs.Updated))
	m.scanned.ObserveTotal(float64(s.Metrics.QueryExecutor.Scanned))
	m.scannedObjects.ObserveTotal(float64(s.Metrics.QueryExecutor.ScannedObjects))

	conn := s.Connections
	m.connectionsAvailable.Observe(float64(conn.Available))
	m.connectionsCurrent.Observe(float64(conn.Current))
	m.connectionsCreated.ObserveTotal(float64(conn.TotalCreated))
	m.connections.ObserveFields(map[string]float64{
		"active":                    optional(conn.Active),
		"threaded":                  optional(conn.Threaded),
		"exhaust_is_master":         optional(conn.ExhaustIsMaster),
		"exhaust_hello":             optional(conn.ExhaustHello),
		"awaiting_topology_changes": optional(conn.AwaitingTopologyChanges),
	})

	m.bytesIn.ObserveTotal(float64(s.Network.BytesIn))
	m.bytesOut.ObserveTotal(float64(s.Network.BytesOut))
	m.requests.ObserveTotal(float64(s.Network.NumRequests))
	const mib = 1 << 20
	m.resident.Observe(float64(s.Memory.Resident) * mib)
	m.virtual.Observe(float64(s.Memory.Virtual) * mib)
	m.pageFaults.ObserveTotal(float64(s.ExtraInfo.PageFaults))

	a := s.Asserts
	m.regular.ObserveTotal(float64(a.Regular))
	m.warning.ObserveTotal(float64(a.Warning))
	m.msg.ObserveTotal(float64(a.Msg))
	m.user.ObserveTotal(float64(a.User))
	m.tripwire.ObserveTotal(float64(a.Tripwire))
	m.rollovers.ObserveTotal(float64(a.Rollovers))
}

func (m *mongoMetrics) observeOptional(s *documentServerStatus, check bool) {
	if v := s.OpLatencies; v != nil {
		m.latencies.observe(check, map[string]float64{
			"reads_ops":       float64(v.Reads.Ops),
			"writes_ops":      float64(v.Writes.Ops),
			"commands_ops":    float64(v.Commands.Ops),
			"reads_micros":    float64(v.Reads.Latency),
			"writes_micros":   float64(v.Writes.Latency),
			"commands_micros": float64(v.Commands.Latency),
		})
	} else {
		m.latencies.observe(check, nil)
	}

	m.slowDNS.observeValue(check, s.Network.NumSlowDNSOperations)
	m.slowSSL.observeValue(check, s.Network.NumSlowSSLOperations)
	cur := s.Metrics.Cursor
	m.cursorTotal.observeValue(check, cur.Open.Total)
	m.cursorNoTimeout.observeValue(check, cur.Open.NoTimeout)
	m.cursorOpened.observeValue(check, cur.TotalOpened)
	m.cursorTimedOut.observeValue(check, cur.TimedOut)
	if v := cur.Lifespan; v != nil {
		m.cursorLifespan.observe(check, map[string]float64{
			"le_1s":   float64(v.LessThan1Second),
			"1s_5s":   float64(v.LessThan5Seconds),
			"5s_15s":  float64(v.LessThan15Seconds),
			"15s_30s": float64(v.LessThan30Seconds),
			"30s_1m":  float64(v.LessThan1Minute),
			"1m_10m":  float64(v.LessThan10Minutes),
			"ge_10m":  float64(v.GreaterThanOrEqual10Minutes),
		})
	} else {
		m.cursorLifespan.observe(check, nil)
	}

	m.observeTransactions(s.Transactions, check)
	m.observeLocks(s.GlobalLock, s.Locks, check)
	m.observeMemory(s.Tcmalloc, s.WiredTiger, check)
}

func (m *mongoMetrics) observeTransactions(tx *documentTransactions, check bool) {
	var commits *documentTransactionsCommitTypes
	if tx != nil {
		m.transactions.observe(check, map[string]float64{
			"active":          optional(tx.CurrentActive),
			"inactive":        optional(tx.CurrentInactive),
			"open":            optional(tx.CurrentOpen),
			"prepared":        optional(tx.CurrentPrepared),
			"total_started":   optional(tx.TotalStarted),
			"total_aborted":   optional(tx.TotalAborted),
			"total_committed": optional(tx.TotalCommitted),
			"total_prepared":  optional(tx.TotalPrepared),
		})
		commits = tx.CommitTypes
	} else {
		m.transactions.observe(check, nil)
	}

	present := commits != nil
	if !present {
		commits = &documentTransactionsCommitTypes{}
	}
	m.noShards.observeCommit(check, commits.NoShards, present)
	m.singleShard.observeCommit(check, commits.SingleShard, present)
	m.singleWriteShard.observeCommit(check, commits.SingleWriteShard, present)
	m.readOnly.observeCommit(check, commits.ReadOnly, present)
	m.twoPhaseCommit.observeCommit(check, commits.TwoPhaseCommit, present)
	m.recoverWithToken.observeCommit(check, commits.RecoverWithToken, present)
}

func (g *optionalGroup) observeCommit(check bool, v documentTransactionsCommitType, ok bool) {
	if !ok {
		g.observe(check, nil)
		return
	}
	g.observe(check, map[string]float64{
		"success":         float64(v.Successful),
		"fail":            float64(v.Initiated - v.Successful),
		"duration_micros": float64(v.SuccessfulDurationMicros),
	})
}

func (m *mongoMetrics) observeLocks(global *documentGlobalLock, locks *documentLocks, check bool) {
	if global != nil {
		activeReaders, activeWriters := math.NaN(), math.NaN()
		queuedReaders, queuedWriters := math.NaN(), math.NaN()
		if v := global.ActiveClients; v != nil {
			activeReaders, activeWriters = float64(v.Readers), float64(v.Writers)
		}
		if v := global.CurrentQueue; v != nil {
			queuedReaders, queuedWriters = float64(v.Readers), float64(v.Writers)
		}
		m.globalLock.observe(check, map[string]float64{
			"active_readers": activeReaders,
			"active_writers": activeWriters,
			"queued_readers": queuedReaders,
			"queued_writers": queuedWriters,
		})
	} else {
		m.globalLock.observe(check, nil)
	}
	if locks == nil {
		locks = &documentLocks{}
	}
	m.global.observeLock(check, locks.Global)
	m.databaseLock.observeLock(check, locks.Database)
	m.collection.observeLock(check, locks.Collection)
	m.mutex.observeLock(check, locks.Mutex)
	m.metadata.observeLock(check, locks.Metadata)
	m.oplog.observeLock(check, locks.Oplog)
}

func (g *optionalGroup) observeLock(check bool, lock *documentLockType) {
	if lock == nil {
		g.observe(check, nil)
		return
	}
	v := lock.AcquireCount
	g.observe(check, map[string]float64{
		"shared":           float64(v.Shared),
		"exclusive":        float64(v.Exclusive),
		"intent_shared":    float64(v.IntentShared),
		"intent_exclusive": float64(v.IntentExclusive),
	})
}

func (m *mongoMetrics) observeMemory(tc *documentTCMallocStatus, wt *documentWiredTiger, check bool) {
	if tc != nil {
		fields := map[string]float64{
			"allocated":         math.NaN(),
			"central_cache":     math.NaN(),
			"transfer_cache":    math.NaN(),
			"thread_cache":      math.NaN(),
			"pageheap_free":     math.NaN(),
			"pageheap_unmapped": math.NaN(),
		}
		if tc.Generic != nil {
			fields["allocated"] = float64(tc.Generic.CurrentAllocatedBytes)
		}
		if v := tc.Tcmalloc; v != nil {
			fields["central_cache"] = float64(v.CentralCacheFreeBytes)
			fields["transfer_cache"] = float64(v.TransferCacheFreeBytes)
			fields["thread_cache"] = float64(v.ThreadCacheFreeBytes)
			fields["pageheap_free"] = float64(v.PageheapFreeBytes)
			fields["pageheap_unmapped"] = float64(v.PageheapUnmappedBytes)
		}
		m.tcmalloc.observe(check, fields)
	} else {
		m.tcmalloc.observe(check, nil)
	}

	if wt == nil {
		m.wiredTiger.observe(check, nil)
		return
	}
	txn, cache := wt.ConcurrentTransaction, wt.Cache
	m.wiredTiger.observe(check, map[string]float64{
		"read_available":     float64(txn.Read.Available),
		"read_out":           float64(txn.Read.Out),
		"write_available":    float64(txn.Write.Available),
		"write_out":          float64(txn.Write.Out),
		"cache_used":         float64(cache.BytesCurrentlyInCache),
		"cache_dirty":        float64(cache.TrackedDirtyBytesInCache),
		"pages_read":         float64(cache.PagesReadIntoCache),
		"pages_written":      float64(cache.PagesWrittenFromCache),
		"unmodified_evicted": float64(cache.UnmodifiedPagesEvicted),
		"modified_evicted":   float64(cache.ModifiedPagesEvicted),
	})
}

func (g *optionalGroup) observeValue(check bool, v *int64) {
	if g.available(check, v != nil) {
		g.ObservePoint(metrix.MeasureSetPoint{Values: []float64{optional(v)}})
	}
}

func optional(v *int64) float64 {
	if v == nil {
		return math.NaN()
	}
	return float64(*v)
}
