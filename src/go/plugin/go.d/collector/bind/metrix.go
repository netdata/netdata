// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	opcode              counterGroup
	ns                  counterGroup
	staleAndPrefetch    counterGroup
	recursiveLimitDrops metrix.SnapshotCounter
	zone                counterGroup
	clients             metrix.SnapshotGauge
	uptime              metrix.SnapshotGauge
	dispatch            counterGroup
	activeQueries       gaugeGroup
	rcode               counterGroup
	otherCodes          metrix.SnapshotCounter
	incomingTypes       counterGroup
	otherIncoming       metrix.SnapshotCounter

	resolver       counterGroup
	clientQuota    metrix.SnapshotCounter
	fetches        metrix.SnapshotGauge
	outgoingTypes  counterGroup
	otherOutgoing  metrix.SnapshotCounter
	cacheHits      metrix.SnapshotCounter
	cacheMisses    metrix.SnapshotCounter
	cacheDeletions counterGroup
	cacheGauges    gaugeGroup
}

// Keys are BIND's statistics-channel names. Only the listed counters become series.
type counterGroup map[string]metrix.SnapshotCounter
type gaugeGroup map[string]metrix.SnapshotGauge

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	v4 := meter.WithLabels(metrix.Label{
		Key:   "ip_version",
		Value: "IPv4",
	})
	v6 := meter.WithLabels(metrix.Label{
		Key:   "ip_version",
		Value: "IPv6",
	})
	udp := meter.WithLabels(metrix.Label{
		Key:   "transport",
		Value: "UDP",
	})
	tcp := meter.WithLabels(metrix.Label{
		Key:   "transport",
		Value: "TCP",
	})
	received := meter.LabelSet(metrix.Label{
		Key:   "direction",
		Value: "received",
	})
	sent := meter.LabelSet(metrix.Label{
		Key:   "direction",
		Value: "sent",
	})

	queryTypes := func(prefix string) counterGroup {
		group := make(counterGroup)
		for _, name := range []string{
			"A", "AAAA", "CNAME", "PTR", "MX", "TXT", "NS", "SOA", "DS", "DNSKEY", "SRV", "HTTPS", "ANY",
		} {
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
		clients: meter.Gauge("recursive_clients"),
		fetches: meter.Gauge("resolver_active_fetches"),
		uptime:  meter.Gauge("uptime_seconds"),
		dispatch: counterGroup{
			"QuerySockFail": meter.Counter("resolver_socket_failures_total"),
			"QueryAbort":    meter.Counter("resolver_query_aborts_total"),
			"Mismatch":      meter.Counter("resolver_mismatches_total"),
		},
		activeQueries: gaugeGroup{
			"QueryCurUDP": udp.Gauge("resolver_active_queries"),
			"QueryCurTCP": tcp.Gauge("resolver_active_queries"),
		},
		incomingTypes: queryTypes("qtype_"),
		outgoingTypes: queryTypes("resolver_qtype_"),
		otherIncoming: meter.Counter("qtype_other_total"),
		otherOutgoing: meter.Counter("resolver_qtype_other_total"),
		otherCodes:    meter.Counter("rcode_other_total"),
		ns: counterGroup{
			"Requestv4":     v4.Counter("requests_by_ip_total"),
			"Requestv6":     v6.Counter("requests_by_ip_total"),
			"QryUDP":        udp.Counter("queries_by_transport_total"),
			"QryTCP":        tcp.Counter("queries_by_transport_total"),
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
			"RPZRewrites":   meter.Counter("policy_rewrites_total"),
			"ReqBadSIG":     meter.Counter("invalid_signatures_total"),
			"ReqBadEDNSVer": meter.Counter("unsupported_edns_versions_total"),
			"QryRecursion":  meter.Counter("recursive_queries_total"),
			"UpdateDone":    meter.Counter("updates_completed_total"),
			"UpdateFail":    meter.Counter("updates_failed_total"),
			"UpdateRej":     meter.Counter("updates_rejected_total"),
			"XfrReqDone":    meter.Counter("transfers_served_total"),
			"XfrRej":        meter.Counter("transfers_rejected_total"),
		},
		recursiveLimitDrops: meter.Counter("recursive_client_limit_drops_total"),
		staleAndPrefetch: counterGroup{
			"QryTryStale":  meter.Counter("stale_answer_attempts_total"),
			"QryUsedStale": meter.Counter("stale_answers_total"),
			"Prefetch":     meter.Counter("cache_prefetches_total"),
		},
		zone: counterGroup{
			"NotifyInv4":  v4.WithLabelSet(received).Counter("zone_notifications_total"),
			"NotifyInv6":  v6.WithLabelSet(received).Counter("zone_notifications_total"),
			"NotifyOutv4": v4.WithLabelSet(sent).Counter("zone_notifications_total"),
			"NotifyOutv6": v6.WithLabelSet(sent).Counter("zone_notifications_total"),
			"NotifyRej":   meter.Counter("rejected_notifications_total"),
			"AXFRReqv4":   v4.Counter("axfr_requests_total"),
			"AXFRReqv6":   v6.Counter("axfr_requests_total"),
			"IXFRReqv4":   v4.Counter("ixfr_requests_total"),
			"IXFRReqv6":   v6.Counter("ixfr_requests_total"),
			"XfrSuccess":  meter.Counter("transfers_received_total"),
			"XfrFail":     meter.Counter("transfers_failed_total"),
		},
		rcode: counterGroup{
			"NOERROR":  meter.Counter("rcode_noerror_total"),
			"NXDOMAIN": meter.Counter("rcode_nxdomain_total"),
			"SERVFAIL": meter.Counter("rcode_servfail_total"),
			"REFUSED":  meter.Counter("rcode_refused_total"),
			"FORMERR":  meter.Counter("rcode_formerr_total"),
		},
		resolver: counterGroup{
			"Queryv4":      v4.Counter("resolver_queries_total"),
			"Queryv6":      v6.Counter("resolver_queries_total"),
			"Responsev4":   v4.Counter("resolver_responses_total"),
			"Responsev6":   v6.Counter("resolver_responses_total"),
			"ZoneQuota":    meter.Counter("resolver_zone_quota_total"),
			"ServerQuota":  meter.Counter("resolver_server_quota_total"),
			"Truncated":    meter.Counter("resolver_truncated_responses_total"),
			"Lame":         meter.Counter("resolver_lame_delegations_total"),
			"EDNS0Fail":    meter.Counter("resolver_edns_failures_total"),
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
		clientQuota: meter.Counter("resolver_client_quota_total"),
		cacheHits:   meter.Counter("cache_query_hits_total"),
		cacheMisses: meter.Counter("cache_query_misses_total"),
		cacheGauges: gaugeGroup{
			"CacheNodes":   meter.Gauge("cache_nodes"),
			"TreeMemInUse": meter.Gauge("cache_tree_memory_bytes"),
			"HeapMemInUse": meter.Gauge("cache_heap_memory_bytes"),
		},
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

func (group gaugeGroup) observe(values counters, sparse bool, labels ...metrix.LabelSet) {
	for name, gauge := range group {
		if v, ok := values[name]; ok || sparse {
			gauge.Observe(float64(v), labels...)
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
	if seconds, ok := s.uptimeSeconds(); ok {
		m.uptime.Observe(seconds)
	}
	// The server dispatch counters are sparse even in XML (resstat).
	// These are independent of each view's resolver counters (resstats).
	if s.Dispatch != nil || s.zeros.base {
		m.dispatch.observe(s.Dispatch, true)
		m.activeQueries.observe(s.Dispatch, true)
	}
	m.opcode.observe(s.OpCodes, false)
	m.ns.observe(s.NSStats, s.zeros.base)
	m.staleAndPrefetch.observe(s.NSStats, s.zeros.staleAndPrefetch)
	if v, ok := s.NSStats["RecLimitDropped"]; ok || s.zeros.recursiveLimit {
		m.recursiveLimitDrops.ObserveTotal(float64(v))
	}
	m.zone.observe(s.ZoneStats, s.zeros.base)
	if v, ok := s.NSStats["RecursClients"]; ok || s.zeros.base {
		m.clients.Observe(float64(v))
	}
	if len(s.RCodes) > 0 {
		m.rcode.observe(s.RCodes, false)
		m.otherCodes.ObserveTotal(m.rcode.other(s.RCodes))
	}
	if s.QTypes != nil || s.zeros.base {
		m.incomingTypes.observe(s.QTypes, true)
		m.otherIncoming.ObserveTotal(m.incomingTypes.other(s.QTypes))
	}
}

func (m *collectorMetrics) observeView(name string, r resolverStats, zeros implicitZeros) {
	view := m.meter.LabelSet(metrix.Label{
		Key:   "view",
		Value: viewLabel(name),
	})
	if r.Stats != nil {
		m.resolver.observe(r.Stats, zeros.base, view)
		if v, ok := r.Stats["ClientQuota"]; ok || zeros.clientQuota {
			m.clientQuota.ObserveTotal(float64(v), view)
		}
		if v, ok := r.Stats["NumFetch"]; ok || zeros.base {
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
		m.cacheGauges.observe(r.CacheStats, false, view)
	}
}
