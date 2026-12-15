// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import "math"

func (m *collectorMetrics) writeServerStatus(s *documentServerStatus) {
	m.writeCommonValues(s)
	for _, section := range m.serverSections(s) {
		section.gauges.observe(section.values)
	}
}

// noteServerSections remembers the sections the server reports, without publishing them.
func (m *collectorMetrics) noteServerSections(s *documentServerStatus) {
	for _, section := range m.serverSections(s) {
		section.gauges.note(section.values)
	}
}

// writeCommonValues publishes the values that every server reports.
func (m *collectorMetrics) writeCommonValues(s *documentServerStatus) {
	m.operations.ObserveTotalFields(map[string]float64{
		"insert":  float64(s.OpCounters.Insert),
		"query":   float64(s.OpCounters.Query),
		"update":  float64(s.OpCounters.Update),
		"delete":  float64(s.OpCounters.Delete),
		"getmore": float64(s.OpCounters.GetMore),
		"command": float64(s.OpCounters.Command),
	})

	m.documents.ObserveTotalFields(map[string]float64{
		"inserted": float64(s.Metrics.Document.Inserted),
		"deleted":  float64(s.Metrics.Document.Deleted),
		"returned": float64(s.Metrics.Document.Returned),
		"updated":  float64(s.Metrics.Document.Updated),
		"scanned":  float64(s.Metrics.QueryExecutor.ScannedObjects),
	})
	m.indexesScanned.ObserveTotal(float64(s.Metrics.QueryExecutor.Scanned))

	m.connections.observe(map[string]float64{
		"available":                 float64(s.Connections.Available),
		"current":                   float64(s.Connections.Current),
		"active":                    valueOrGap(s.Connections.Active),
		"threaded":                  valueOrGap(s.Connections.Threaded),
		"exhaust_is_master":         valueOrGap(s.Connections.ExhaustIsMaster),
		"exhaust_hello":             valueOrGap(s.Connections.ExhaustHello),
		"awaiting_topology_changes": valueOrGap(s.Connections.AwaitingTopologyChanges),
	})
	m.connectionsCreated.ObserveTotal(float64(s.Connections.TotalCreated))

	m.network.ObserveTotalFields(map[string]float64{
		"bytes_in":  float64(s.Network.BytesIn),
		"bytes_out": float64(s.Network.BytesOut),
		"requests":  float64(s.Network.NumRequests),
	})

	const bytesPerMiB = 1 << 20
	m.memory.observe(map[string]float64{
		"resident": float64(s.Memory.Resident * bytesPerMiB),
		"virtual":  float64(s.Memory.Virtual * bytesPerMiB),
	})
	m.memoryPageFaults.ObserveTotal(float64(s.ExtraInfo.PageFaults))

	m.asserts.ObserveTotalFields(map[string]float64{
		"regular":   float64(s.Asserts.Regular),
		"warning":   float64(s.Asserts.Warning),
		"msg":       float64(s.Asserts.Msg),
		"user":      float64(s.Asserts.User),
		"tripwire":  float64(s.Asserts.Tripwire),
		"rollovers": float64(s.Asserts.Rollovers),
	})
}

// serverSection is a part of serverStatus that the server may leave out. values is nil when it did.
type serverSection struct {
	gauges *optionalGaugeSet
	values map[string]float64
}

// serverSections pairs each optional section with the values of this reply.
func (m *collectorMetrics) serverSections(s *documentServerStatus) []serverSection {
	cursor := s.Metrics.Cursor

	sections := []serverSection{
		{&m.latency, latencyValues(s.OpLatencies)},
		{&m.networkSlowDNS, singleValue(s.Network.NumSlowDNSOperations)},
		{&m.networkSlowSSL, singleValue(s.Network.NumSlowSSLOperations)},
		{&m.cursorsOpen, singleValue(cursor.Open.Total)},
		{&m.cursorsOpenNoTimeout, singleValue(cursor.Open.NoTimeout)},
		{&m.cursorsOpened, singleValue(cursor.TotalOpened)},
		{&m.cursorsTimedOut, singleValue(cursor.TimedOut)},
		{&m.cursorLifespan, cursorLifespanValues(cursor.Lifespan)},
		{&m.transactions, transactionValues(s.Transactions)},
		{&m.globalLock, globalLockValues(s.GlobalLock)},
		{&m.tcmalloc, tcmallocValues(s.TCMalloc)},
		{&m.wiredTiger, wiredTigerValues(s.WiredTiger)},
	}
	for i, commit := range commitTypes {
		section := serverSection{
			gauges: &m.transactionCommits[i],
		}
		if s.Transactions != nil && s.Transactions.CommitTypes != nil {
			section.values = commitValues(commit.from(s.Transactions.CommitTypes))
		}
		sections = append(sections, section)
	}
	for i, lock := range lockTypes {
		section := serverSection{
			gauges: &m.locks[i],
		}
		if s.Locks != nil {
			section.values = lockValues(lock.from(s.Locks))
		}
		sections = append(sections, section)
	}

	return sections
}

func singleValue(v *int64) map[string]float64 {
	if v == nil {
		return nil
	}
	return map[string]float64{"value": float64(*v)}
}

func latencyValues(v *documentOpLatencies) map[string]float64 {
	if v == nil {
		return nil
	}
	return map[string]float64{
		"reads_ops":       float64(v.Reads.Ops),
		"writes_ops":      float64(v.Writes.Ops),
		"commands_ops":    float64(v.Commands.Ops),
		"reads_micros":    float64(v.Reads.Latency),
		"writes_micros":   float64(v.Writes.Latency),
		"commands_micros": float64(v.Commands.Latency),
	}
}

func cursorLifespanValues(v *documentCursorLifespan) map[string]float64 {
	if v == nil {
		return nil
	}
	return map[string]float64{
		"le_1s":   float64(v.LessThan1Second),
		"1s_5s":   float64(v.LessThan5Seconds),
		"5s_15s":  float64(v.LessThan15Seconds),
		"15s_30s": float64(v.LessThan30Seconds),
		"30s_1m":  float64(v.LessThan1Minute),
		"1m_10m":  float64(v.LessThan10Minutes),
		"ge_10m":  float64(v.GreaterThanOrEqual10Minutes),
	}
}

func transactionValues(v *documentTransactions) map[string]float64 {
	if v == nil {
		return nil
	}
	return map[string]float64{
		"active":          valueOrGap(v.CurrentActive),
		"inactive":        valueOrGap(v.CurrentInactive),
		"open":            valueOrGap(v.CurrentOpen),
		"prepared":        valueOrGap(v.CurrentPrepared),
		"total_started":   valueOrGap(v.TotalStarted),
		"total_aborted":   valueOrGap(v.TotalAborted),
		"total_committed": valueOrGap(v.TotalCommitted),
		"total_prepared":  valueOrGap(v.TotalPrepared),
	}
}

func commitValues(v *documentCommitType) map[string]float64 {
	return map[string]float64{
		"success":         float64(v.Successful),
		"fail":            float64(v.Initiated - v.Successful),
		"duration_micros": float64(v.SuccessfulDurationMicros),
	}
}

func globalLockValues(v *documentGlobalLock) map[string]float64 {
	if v == nil {
		return nil
	}
	values := map[string]float64{
		"active_readers": math.NaN(),
		"active_writers": math.NaN(),
		"queued_readers": math.NaN(),
		"queued_writers": math.NaN(),
	}
	if clients := v.ActiveClients; clients != nil {
		values["active_readers"] = float64(clients.Readers)
		values["active_writers"] = float64(clients.Writers)
	}
	if queue := v.CurrentQueue; queue != nil {
		values["queued_readers"] = float64(queue.Readers)
		values["queued_writers"] = float64(queue.Writers)
	}
	return values
}

func lockValues(v *documentLockType) map[string]float64 {
	if v == nil {
		return nil
	}
	return map[string]float64{
		"shared":           float64(v.AcquireCount.Shared),
		"exclusive":        float64(v.AcquireCount.Exclusive),
		"intent_shared":    float64(v.AcquireCount.IntentShared),
		"intent_exclusive": float64(v.AcquireCount.IntentExclusive),
	}
}

func tcmallocValues(v *documentTCMalloc) map[string]float64 {
	if v == nil {
		return nil
	}
	values := map[string]float64{
		"allocated":         math.NaN(),
		"central_cache":     math.NaN(),
		"transfer_cache":    math.NaN(),
		"thread_cache":      math.NaN(),
		"pageheap_free":     math.NaN(),
		"pageheap_unmapped": math.NaN(),
	}
	if generic := v.Generic; generic != nil {
		values["allocated"] = float64(generic.CurrentAllocatedBytes)
	}
	if tcmalloc := v.TCMalloc; tcmalloc != nil {
		values["central_cache"] = float64(tcmalloc.CentralCacheFreeBytes)
		values["transfer_cache"] = float64(tcmalloc.TransferCacheFreeBytes)
		values["thread_cache"] = float64(tcmalloc.ThreadCacheFreeBytes)
		values["pageheap_free"] = float64(tcmalloc.PageheapFreeBytes)
		values["pageheap_unmapped"] = float64(tcmalloc.PageheapUnmappedBytes)
	}
	return values
}

func wiredTigerValues(v *documentWiredTiger) map[string]float64 {
	if v == nil {
		return nil
	}
	return map[string]float64{
		"read_available":     float64(v.ConcurrentTransaction.Read.Available),
		"read_out":           float64(v.ConcurrentTransaction.Read.Out),
		"write_available":    float64(v.ConcurrentTransaction.Write.Available),
		"write_out":          float64(v.ConcurrentTransaction.Write.Out),
		"cache_used":         float64(v.Cache.BytesCurrentlyInCache),
		"cache_dirty":        float64(v.Cache.TrackedDirtyBytesInCache),
		"pages_read":         float64(v.Cache.PagesReadIntoCache),
		"pages_written":      float64(v.Cache.PagesWrittenFromCache),
		"unmodified_evicted": float64(v.Cache.UnmodifiedPagesEvicted),
		"modified_evicted":   float64(v.Cache.ModifiedPagesEvicted),
	}
}
