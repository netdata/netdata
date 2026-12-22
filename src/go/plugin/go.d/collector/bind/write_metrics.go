// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *serverMetrics) observe(s *serverStats) {
	if seconds, ok := s.uptimeSeconds(); ok {
		m.uptime.Observe(seconds)
	}
	m.opcodes.observe(s.OpCodes, false)
	if len(s.RCodes) > 0 {
		m.rcodes.observe(s.RCodes, false)
		m.otherRcodes.ObserveTotal(m.rcodes.sumOthers(s.RCodes))
	}
	if s.QTypes != nil || s.zeros.base {
		m.qtypes.observe(s.QTypes, true)
		m.otherQtypes.ObserveTotal(m.qtypes.sumOthers(s.QTypes))
	}
	m.nsstats.observe(s.NSStats, s.zeros.base)
	m.staleAndPrefetch.observe(s.NSStats, s.zeros.staleAndPrefetch)
	if v, ok := s.NSStats["RecLimitDropped"]; ok || s.zeros.recursiveLimit {
		m.recursiveLimitDrops.ObserveTotal(float64(v))
	}
	if v, ok := s.NSStats["RecursClients"]; ok || s.zeros.base {
		m.recursiveClients.Observe(float64(v))
	}
	m.zonestats.observe(s.ZoneStats, s.zeros.base)
	// The server dispatch counters are sparse even in XML (resstat).
	// They are independent of each view's resolver counters (resstats).
	if s.Dispatch != nil || s.zeros.base {
		m.dispatch.observe(s.Dispatch, true)
		m.dispatchActive.observe(s.Dispatch, true)
	}
}

func (m *viewMetrics) observe(name string, r resolverStats, zeros implicitZeros) {
	view := m.meter.LabelSet(metrix.Label{
		Key:   "view",
		Value: viewLabel(name),
	})

	if r.Stats != nil {
		m.resstats.observe(r.Stats, zeros.base, view)
		if v, ok := r.Stats["ClientQuota"]; ok || zeros.clientQuota {
			m.clientQuota.ObserveTotal(float64(v), view)
		}
		if v, ok := r.Stats["NumFetch"]; ok || zeros.base {
			m.fetches.Observe(float64(v), view)
		}
	}
	if r.QTypes != nil {
		m.qtypes.observe(r.QTypes, true, view)
		m.otherQtypes.ObserveTotal(m.qtypes.sumOthers(r.QTypes), view)
	}
	if r.CacheStats != nil {
		// Cache statistics are explicit in both formats, even on an idle server.
		// The hit and miss percentages need the same interval for both counters.
		hits, hasHits := r.CacheStats["QueryHits"]
		misses, hasMisses := r.CacheStats["QueryMisses"]
		if hasHits && hasMisses {
			m.cacheHits.ObserveTotal(float64(hits), view)
			m.cacheMisses.ObserveTotal(float64(misses), view)
		}
		m.cacheDeletions.observe(r.CacheStats, false, view)
		m.cacheGauges.observe(r.CacheStats, false, view)
	}
}

// observe publishes each listed counter. With absentIsZero, a counter missing
// from values is published as zero; otherwise it is left out.
func (group counterGroup) observe(values counters, absentIsZero bool, labels ...metrix.LabelSet) {
	for name, counter := range group {
		if v, ok := values[name]; ok || absentIsZero {
			counter.ObserveTotal(float64(v), labels...)
		}
	}
}

func (group gaugeGroup) observe(values counters, absentIsZero bool, labels ...metrix.LabelSet) {
	for name, gauge := range group {
		if v, ok := values[name]; ok || absentIsZero {
			gauge.Observe(float64(v), labels...)
		}
	}
}

// sumOthers totals the values the group does not list. BIND suppresses unused
// query types in both formats; the sum includes BIND's own Others bucket.
func (group counterGroup) sumOthers(values counters) float64 {
	var sum float64
	for name, v := range values {
		if _, ok := group[name]; !ok {
			sum += float64(v)
		}
	}
	return sum
}
