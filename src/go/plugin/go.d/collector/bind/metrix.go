// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	opcode        counterGroup
	ns            counterGroup
	zone          counterGroup
	clients       metrix.SnapshotGauge
	rcode         counterGroup
	otherCodes    metrix.SnapshotCounter
	incomingTypes counterGroup
	otherIncoming metrix.SnapshotCounter

	resolver       counterGroup
	fetches        metrix.SnapshotGauge
	outgoingTypes  counterGroup
	otherOutgoing  metrix.SnapshotCounter
	cacheHits      metrix.SnapshotCounter
	cacheMisses    metrix.SnapshotCounter
	cacheDeletions counterGroup
	nodes          metrix.SnapshotGauge
}

// Keys are BIND's statistics-channel names. Only the listed counters become series.
type counterGroup map[string]metrix.SnapshotCounter

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	queryTypes := func(prefix string) counterGroup {
		group := make(counterGroup)
		for _, name := range []string{"A", "AAAA", "PTR", "MX", "TXT", "NS", "SOA", "SRV", "HTTPS", "ANY"} {
			group[name] = meter.Counter(prefix + strings.ToLower(name) + "_total")
		}
		return group
	}
	return collectorMetrics{
		meter: meter,
		opcode: counterGroup{
			"QUERY":  meter.Counter("queries_total"),
			"NOTIFY": meter.Counter("notifications_total"),
			"UPDATE": meter.Counter("update_requests_total"),
		},
		clients:       meter.Gauge("recursive_clients"),
		fetches:       meter.Gauge("resolver_active_fetches"),
		nodes:         meter.Gauge("cache_nodes"),
		incomingTypes: queryTypes("qtype_"),
		outgoingTypes: queryTypes("resolver_qtype_"),
		otherIncoming: meter.Counter("qtype_other_total"),
		otherOutgoing: meter.Counter("resolver_qtype_other_total"),
		otherCodes:    meter.Counter("rcode_other_total"),
		ns: counterGroup{
			"Requestv4":     meter.Counter("requests_ipv4_total"),
			"Requestv6":     meter.Counter("requests_ipv6_total"),
			"QryUDP":        meter.Counter("queries_udp_total"),
			"QryTCP":        meter.Counter("queries_tcp_total"),
			"Response":      meter.Counter("responses_total"),
			"QrySuccess":    meter.Counter("positive_answers_total"),
			"QryNxrrset":    meter.Counter("empty_answers_total"),
			"QryReferral":   meter.Counter("referrals_total"),
			"QryNXDOMAIN":   meter.Counter("nonexistent_domains_total"),
			"QryAuthAns":    meter.Counter("authoritative_answers_total"),
			"QryNoauthAns":  meter.Counter("non_authoritative_answers_total"),
			"QryDropped":    meter.Counter("dropped_queries_total"),
			"QryDuplicate":  meter.Counter("duplicate_queries_total"),
			"AuthQryRej":    meter.Counter("rejected_authoritative_total"),
			"RecQryRej":     meter.Counter("rejected_recursive_total"),
			"TruncatedResp": meter.Counter("truncated_responses_total"),
			"RateDropped":   meter.Counter("rate_dropped_total"),
			"RateSlipped":   meter.Counter("rate_slipped_total"),
			"QryRecursion":  meter.Counter("recursive_queries_total"),
			"UpdateDone":    meter.Counter("updates_completed_total"),
			"UpdateFail":    meter.Counter("updates_failed_total"),
			"UpdateRej":     meter.Counter("updates_rejected_total"),
			"XfrReqDone":    meter.Counter("transfers_served_total"),
			"XfrRej":        meter.Counter("transfers_rejected_total"),
		},
		zone: counterGroup{
			"XfrSuccess": meter.Counter("transfers_received_total"),
			"XfrFail":    meter.Counter("transfers_failed_total"),
		},
		rcode: counterGroup{
			"NOERROR":  meter.Counter("rcode_noerror_total"),
			"NXDOMAIN": meter.Counter("rcode_nxdomain_total"),
			"SERVFAIL": meter.Counter("rcode_servfail_total"),
			"REFUSED":  meter.Counter("rcode_refused_total"),
			"FORMERR":  meter.Counter("rcode_formerr_total"),
		},
		resolver: counterGroup{
			"Queryv4":      meter.Counter("resolver_queries_ipv4_total"),
			"Queryv6":      meter.Counter("resolver_queries_ipv6_total"),
			"Responsev4":   meter.Counter("resolver_responses_ipv4_total"),
			"Responsev6":   meter.Counter("resolver_responses_ipv6_total"),
			"QueryTimeout": meter.Counter("resolver_timeouts_total"),
			"Retry":        meter.Counter("resolver_retries_total"),
			"SERVFAIL":     meter.Counter("resolver_servfail_total"),
			"REFUSED":      meter.Counter("resolver_refused_total"),
			"FORMERR":      meter.Counter("resolver_formerr_total"),
			"OtherError":   meter.Counter("resolver_other_errors_total"),
			"NXDOMAIN":     meter.Counter("resolver_nxdomain_total"),
			"QryRTT10":     meter.Counter("resolver_rtt_10_total"),
			"QryRTT100":    meter.Counter("resolver_rtt_100_total"),
			"QryRTT500":    meter.Counter("resolver_rtt_500_total"),
			"QryRTT800":    meter.Counter("resolver_rtt_800_total"),
			"QryRTT1600":   meter.Counter("resolver_rtt_1600_total"),
			"QryRTT1600+":  meter.Counter("resolver_rtt_overflow_total"),
			"ValOk":        meter.Counter("validation_positive_total"),
			"ValNegOk":     meter.Counter("validation_negative_total"),
			"ValFail":      meter.Counter("validation_failed_total"),
		},
		cacheHits:   meter.Counter("cache_query_hits_total"),
		cacheMisses: meter.Counter("cache_query_misses_total"),
		cacheDeletions: counterGroup{
			"DeleteLRU": meter.Counter("cache_lru_deletions_total"),
			"DeleteTTL": meter.Counter("cache_ttl_deletions_total"),
		},
	}
}

func (group counterGroup) observe(values counters, sparse bool, labels ...metrix.LabelSet) {
	for name, counter := range group {
		if v, ok := values[name]; ok || sparse {
			counter.ObserveTotal(float64(v), labels...)
		}
	}
}

// BIND suppresses unused query types in both formats. Keep uncommon types and
// response codes in one residual dimension, including BIND's own Others bucket.
func (group counterGroup) other(values counters) float64 {
	var sum float64
	for name, v := range values {
		if _, ok := group[name]; !ok {
			sum += float64(v)
		}
	}
	return sum
}

func (m *collectorMetrics) observeServer(s *serverStats) {
	m.opcode.observe(s.OpCodes, false)
	m.ns.observe(s.NSStats, s.sparse)
	m.zone.observe(s.ZoneStats, s.sparse)
	if v, ok := s.NSStats["RecursClients"]; ok || s.sparse {
		m.clients.Observe(float64(v))
	}
	if len(s.RCodes) > 0 {
		m.rcode.observe(s.RCodes, false)
		m.otherCodes.ObserveTotal(m.rcode.other(s.RCodes))
	}
	if s.QTypes != nil || s.sparse {
		m.incomingTypes.observe(s.QTypes, true)
		m.otherIncoming.ObserveTotal(m.incomingTypes.other(s.QTypes))
	}
}

func (m *collectorMetrics) observeView(name string, r resolverStats, sparse bool) {
	view := m.meter.LabelSet(metrix.Label{
		Key:   "view",
		Value: viewLabel(name),
	})
	if r.Stats != nil {
		m.resolver.observe(r.Stats, sparse, view)
		if v, ok := r.Stats["NumFetch"]; ok || sparse {
			m.fetches.Observe(float64(v), view)
		}
	}
	if r.QTypes != nil {
		m.outgoingTypes.observe(r.QTypes, true, view)
		m.otherOutgoing.ObserveTotal(m.outgoingTypes.other(r.QTypes), view)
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
		if v, ok := r.CacheStats["CacheNodes"]; ok {
			m.nodes.Observe(float64(v), view)
		}
	}
}
