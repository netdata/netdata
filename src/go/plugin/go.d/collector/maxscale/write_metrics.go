// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// writeThreads writes the totals of all threads. Values that MaxScale does not report get no chart.
func (m *collectorMetrics) writeThreads(threads []thread) {
	var total threadStats
	states := make(map[string]int)
	for i := range threads {
		stats := &threads[i].Attributes.Stats
		total.add(stats)
		if stats.State != "" {
			states[stats.State]++
		}
	}

	m.threadReads.ObserveTotal(float64(total.Reads))
	m.threadWrites.ObserveTotal(float64(total.Writes))
	m.threadAccepts.ObserveTotal(float64(total.Accepts))
	m.threadErrors.ObserveTotal(float64(total.Errors))
	m.threadHangups.ObserveTotal(float64(total.Hangups))
	m.threadFDs.Observe(float64(total.CurrentDescriptors))
	if total.Sessions != nil {
		m.threadSessions.Observe(float64(*total.Sessions))
	}
	if total.Zombies != nil {
		m.threadZombies.Observe(float64(*total.Zombies))
	}

	if len(states) > 0 {
		m.threadsActive.Observe(float64(states["Active"]))
		m.threadsDraining.Observe(float64(states["Draining"]))
		m.threadsDormant.Observe(float64(states["Dormant"]))
	}

	m.qcCacheHits.ObserveTotal(float64(total.QCCache.Hits))
	m.qcCacheMisses.ObserveTotal(float64(total.QCCache.Misses))
	m.qcCacheInserts.ObserveTotal(float64(total.QCCache.Inserts))
	m.qcCacheEvictions.ObserveTotal(float64(total.QCCache.Evictions))
}

func (m *collectorMetrics) writeServer(srv *server) {
	labels := m.meter.LabelSet(
		metrix.Label{
			Key:   "server",
			Value: srv.Name,
		},
		metrix.Label{
			Key:   "address",
			Value: srv.address(),
		},
	)
	m.serverState.ObserveStateSet(metrix.StateSetPoint{
		States: srv.activeStates(),
	}, labels)
	m.serverConnections.Observe(float64(srv.Attributes.Statistics.Connections), labels)
}

// add adds the numbers of another thread.
func (s *threadStats) add(other *threadStats) {
	s.Sessions = addReported(s.Sessions, other.Sessions)
	s.Zombies = addReported(s.Zombies, other.Zombies)
	s.Reads += other.Reads
	s.Writes += other.Writes
	s.Accepts += other.Accepts
	s.Errors += other.Errors
	s.Hangups += other.Hangups
	s.CurrentDescriptors += other.CurrentDescriptors
	s.QCCache.Hits += other.QCCache.Hits
	s.QCCache.Misses += other.QCCache.Misses
	s.QCCache.Inserts += other.QCCache.Inserts
	s.QCCache.Evictions += other.QCCache.Evictions
}

// addReported adds two values that can be nil, which means not reported. The sum is nil only if both are.
func addReported(a, b *int64) *int64 {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	sum := *a + *b
	return &sum
}
