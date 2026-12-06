// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

// resetMetrics starts a cycle: it clears the previous cycle's observations and query results.
func (c *Collector) resetMetrics() {
	c.queries.beginCycle()
	c.mx.serverMetrics = serverMetrics{}
	for name, m := range c.mx.dbs {
		c.mx.dbs[name] = &dbMetrics{
			inst:         m.inst,
			name:         m.name,
			listed:       m.listed,
			ratioSent:    m.ratioSent,
			xactCommit:   incDelta{prev: m.xactCommit.prev},
			xactRollback: incDelta{prev: m.xactRollback.prev},
			blksRead:     incDelta{prev: m.blksRead.prev},
			blksHit:      incDelta{prev: m.blksHit.prev},
			tupReturned:  incDelta{prev: m.tupReturned.prev},
			tupFetched:   incDelta{prev: m.tupFetched.prev},
		}
	}
	for _, m := range c.mx.tables {
		if !m.updated {
			m.sampled = false
		}
		if !m.ioUpdated {
			m.ioSampled = false
		}
		m.updated, m.ioUpdated = false, false
	}
	for _, m := range c.mx.indexes {
		m.updated = false
	}
	for name, m := range c.mx.replApps {
		c.mx.replApps[name] = &replStandbyAppMetrics{inst: m.inst, name: m.name}
	}
	for name, m := range c.mx.replSlots {
		c.mx.replSlots[name] = &replSlotMetrics{inst: m.inst, name: m.name}
	}
}

// deriveMetrics computes the values that need the previous observation, advances those baselines and drops the
// databases, standby applications and slots that a successful listing no longer shows; a failed listing drops
// nothing. It ends every successful collection, Check included, so the first Collect after Check measures deltas from
// Check's observation; the transactions ratio instead follows what was sent (ratioSent), as the Agent's
// percentage-of-incremental-row algorithm did.
func (c *Collector) deriveMetrics() {
	ok := &c.queries.ok
	if ok[opXactQueryRunningTime] {
		c.mx.xactTimeHist.commitSample()
		c.mx.queryTimeHist.commitSample()
	}

	for name, m := range c.mx.dbs {
		if ok[opDatabaseStats] {
			m.listed = m.statsRead
		}
		if !m.listed {
			delete(c.mx.dbs, name)
			continue
		}
		// A database whose statistics were not read keeps its baselines: the next delta spans the gap.
		if !m.statsRead {
			continue
		}
		m.blksReadPerc = calcDeltaPercentage(m.blksRead, m.blksHit)
		m.tupFetchedPerc = calcPercentage(m.tupFetched.delta(), m.tupReturned.delta())
		m.xactCommitPerc, m.xactRollbackPerc = rowPercentages(m.ratioSent, m.xactCommit, m.xactRollback)
		m.blksRead.prev, m.blksHit.prev = m.blksRead.last, m.blksHit.last
		m.tupReturned.prev, m.tupFetched.prev = m.tupReturned.last, m.tupFetched.last
		m.xactCommit.prev, m.xactRollback.prev = m.xactCommit.last, m.xactRollback.last
	}

	for _, m := range c.mx.tables {
		if !m.updated && !m.ioUpdated {
			continue
		}
		deriveTableStats(m)
		deriveTableIO(m)
	}

	// The delta and lag queries list the same pg_stat_replication rows.
	if ok[opStandbyWALDelta] || ok[opStandbyWALLag] {
		for name, m := range c.mx.replApps {
			if delta, lag := m.listed(ok); !delta && !lag {
				delete(c.mx.replApps, name)
			}
		}
	}
	if ok[opReplicationSlotFiles] {
		for name, m := range c.mx.replSlots {
			if !m.updated {
				delete(c.mx.replSlots, name)
			}
		}
	}
}

// Each table source advances only its own measurements and derivative baselines.
func deriveTableStats(m *tableMetrics) {
	m.nTupHotUpdPerc = derivedPerc{}
	if !m.updated {
		m.sampled = false
		return
	}
	if m.sampled && m.nTupHotUpd.delta() >= 0 && m.nTupUpd.delta() >= 0 {
		m.nTupHotUpdPerc = derivedPerc{value: calcPercentage(m.nTupHotUpd.delta(), m.nTupUpd.delta()), ok: true}
	}
	m.sampled = true
	m.nTupHotUpd.prev, m.nTupUpd.prev = m.nTupHotUpd.last, m.nTupUpd.last
}

func deriveTableIO(m *tableMetrics) {
	if !m.ioUpdated {
		m.ioSampled = false
		m.heapBlksReadPerc, m.idxBlksReadPerc = derivedPerc{}, derivedPerc{}
		m.toastBlksReadPerc, m.tidxBlksReadPerc = derivedPerc{}, derivedPerc{}
		return
	}
	m.heapBlksReadPerc = deriveIOPair(&m.heapBlksRead, &m.heapBlksHit, m.ioSampled)
	m.idxBlksReadPerc = deriveIOPair(&m.idxBlksRead, &m.idxBlksHit, m.ioSampled)
	m.toastBlksReadPerc = deriveIOPair(&m.toastBlksRead, &m.toastBlksHit, m.ioSampled)
	m.tidxBlksReadPerc = deriveIOPair(&m.tidxBlksRead, &m.tidxBlksHit, m.ioSampled)
	m.ioSampled = true
}

// deriveIOPair returns the miss percentage of an I/O pair (-1 marks an unknown value) and advances its baselines.
func deriveIOPair(read, hit *incDelta, sampled bool) derivedPerc {
	if read.last < 0 || hit.last < 0 {
		read.prev, hit.prev = -1, -1
		return derivedPerc{}
	}
	var perc derivedPerc
	if sampled && read.prev >= 0 && hit.prev >= 0 && read.delta() >= 0 && hit.delta() >= 0 {
		perc = derivedPerc{value: calcDeltaPercentage(*read, *hit), ok: true}
	}
	read.prev, hit.prev = read.last, hit.last
	return perc
}

// rowPercentages returns each counter's share of the pair's increase since the previous observation, as the Agent
// computes a percentage-of-incremental-row chart: 0 for the first sample sent and when neither increased; a counter
// that went backwards (a statistics reset) counts as no increase.
func rowPercentages(sent bool, a, b incDelta) (float64, float64) {
	if !sent {
		return 0, 0
	}
	da, db := max(a.delta(), 0), max(b.delta(), 0)
	total := da + db
	if total == 0 {
		return 0, 0
	}
	return 100 * float64(da) / float64(total), 100 * float64(db) / float64(total)
}

func calcPercentage(value, total int64) (v int64) {
	if total == 0 {
		return 0
	}
	if v = value * 100 / total; v < 0 {
		v = -v
	}
	return v
}

func calcDeltaPercentage(a, b incDelta) int64 {
	return calcPercentage(a.delta(), a.delta()+b.delta())
}
