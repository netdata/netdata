// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// counterGroup and gaugeGroup map BIND's statistics-channel names to the
// instruments that publish them. Only the listed names become series.
type (
	counterGroup map[string]metrix.SnapshotCounter
	gaugeGroup   map[string]metrix.SnapshotGauge
)

// recordTypes have their own dimension in both record type charts.
// Other types are summed into one residual dimension.
var recordTypes = []string{"A", "AAAA", "CNAME", "PTR", "MX", "TXT", "NS", "SOA", "DS", "DNSKEY", "SRV", "HTTPS", "ANY"}

type collectorMetrics struct {
	server serverMetrics
	view   viewMetrics
}

// serverMetrics read the server-wide groups, which include every view.
type serverMetrics struct {
	uptime              metrix.SnapshotGauge
	opcodes             counterGroup
	rcodes              counterGroup
	otherRcodes         metrix.SnapshotCounter
	qtypes              counterGroup
	otherQtypes         metrix.SnapshotCounter
	nsstats             counterGroup
	staleAndPrefetch    counterGroup
	recursiveLimitDrops metrix.SnapshotCounter
	recursiveClients    metrix.SnapshotGauge
	zonestats           counterGroup
	dispatch            counterGroup
	dispatchActive      gaugeGroup
}

// viewMetrics read the resolver and cache groups of each selected view.
type viewMetrics struct {
	meter          metrix.SnapshotMeter
	resstats       counterGroup
	clientQuota    metrix.SnapshotCounter
	fetches        metrix.SnapshotGauge
	qtypes         counterGroup
	otherQtypes    metrix.SnapshotCounter
	cacheHits      metrix.SnapshotCounter
	cacheMisses    metrix.SnapshotCounter
	cacheDeletions counterGroup
	cacheGauges    gaugeGroup
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		server: newServerMetrics(meter),
		view:   newViewMetrics(meter),
	}
}

func newServerMetrics(meter metrix.SnapshotMeter) serverMetrics {
	v4, v6 := withLabel(meter, "ip_version", "IPv4"), withLabel(meter, "ip_version", "IPv6")
	udp, tcp := withLabel(meter, "transport", "UDP"), withLabel(meter, "transport", "TCP")
	received := meter.LabelSet(metrix.Label{
		Key:   "direction",
		Value: "received",
	})
	sent := meter.LabelSet(metrix.Label{
		Key:   "direction",
		Value: "sent",
	})

	return serverMetrics{
		uptime: meter.Gauge("uptime_seconds"),
		opcodes: counterGroup{
			"QUERY":  meter.Counter("queries_total"),
			"NOTIFY": meter.Counter("notifications_total"),
			"UPDATE": meter.Counter("update_requests_total"),
		},
		rcodes: counterGroup{
			"NOERROR":  meter.Counter("rcode_noerror_total"),
			"NXDOMAIN": meter.Counter("rcode_nxdomain_total"),
			"SERVFAIL": meter.Counter("rcode_servfail_total"),
			"REFUSED":  meter.Counter("rcode_refused_total"),
			"FORMERR":  meter.Counter("rcode_formerr_total"),
		},
		otherRcodes: meter.Counter("rcode_other_total"),
		qtypes:      newRecordTypeCounters(meter, "qtype_"),
		otherQtypes: meter.Counter("qtype_other_total"),
		nsstats: counterGroup{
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
		staleAndPrefetch: counterGroup{
			"QryTryStale":  meter.Counter("stale_answer_attempts_total"),
			"QryUsedStale": meter.Counter("stale_answers_total"),
			"Prefetch":     meter.Counter("cache_prefetches_total"),
		},
		recursiveLimitDrops: meter.Counter("recursive_client_limit_drops_total"),
		recursiveClients:    meter.Gauge("recursive_clients"),
		zonestats: counterGroup{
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
		dispatch: counterGroup{
			"QuerySockFail": meter.Counter("resolver_socket_failures_total"),
			"QueryAbort":    meter.Counter("resolver_query_aborts_total"),
			"Mismatch":      meter.Counter("resolver_mismatches_total"),
		},
		dispatchActive: gaugeGroup{
			"QueryCurUDP": udp.Gauge("resolver_active_queries"),
			"QueryCurTCP": tcp.Gauge("resolver_active_queries"),
		},
	}
}

func newViewMetrics(meter metrix.SnapshotMeter) viewMetrics {
	v4, v6 := withLabel(meter, "ip_version", "IPv4"), withLabel(meter, "ip_version", "IPv6")

	return viewMetrics{
		meter: meter,
		resstats: counterGroup{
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
		fetches:     meter.Gauge("resolver_active_fetches"),
		qtypes:      newRecordTypeCounters(meter, "resolver_qtype_"),
		otherQtypes: meter.Counter("resolver_qtype_other_total"),
		cacheHits:   meter.Counter("cache_query_hits_total"),
		cacheMisses: meter.Counter("cache_query_misses_total"),
		cacheDeletions: counterGroup{
			"DeleteLRU": meter.Counter("cache_lru_deletions_total"),
			"DeleteTTL": meter.Counter("cache_ttl_deletions_total"),
		},
		cacheGauges: gaugeGroup{
			"CacheNodes":   meter.Gauge("cache_nodes"),
			"TreeMemInUse": meter.Gauge("cache_tree_memory_bytes"),
			"HeapMemInUse": meter.Gauge("cache_heap_memory_bytes"),
		},
	}
}

func newRecordTypeCounters(meter metrix.SnapshotMeter, prefix string) counterGroup {
	group := make(counterGroup, len(recordTypes))
	for _, name := range recordTypes {
		group[name] = meter.Counter(prefix + strings.ToLower(name) + "_total")
	}
	return group
}

func withLabel(meter metrix.SnapshotMeter, key, value string) metrix.SnapshotMeter {
	return meter.WithLabels(metrix.Label{
		Key:   key,
		Value: value,
	})
}
