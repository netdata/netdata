// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type metrics struct {
	queries        metrix.SnapshotMeasureSetCounter
	percentBlocked metrix.SnapshotGauge
	queryTypes     metrix.SnapshotMeasureSetCounter
	queryStatus    metrix.SnapshotMeasureSetCounter
	replyTypes     metrix.SnapshotMeasureSetCounter
	activeClients  metrix.SnapshotGauge
	gravity        metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")

	return metrics{
		queries:        meter.MeasureSetCounter("queries", measureFields("total", "cached", "blocked", "forwarded")),
		percentBlocked: meter.Gauge("queries_percent_blocked"),
		queryTypes: meter.MeasureSetCounter("queries_types", measureFields(
			"A", "AAAA", "ANY", "SRV", "SOA", "PTR", "TXT", "NAPTR", "MX", "DS", "RRSIG", "DNSKEY", "NS",
			"SVCB", "HTTPS", "OTHER",
		)),
		queryStatus: meter.MeasureSetCounter("queries_status", measureFields(
			"UNKNOWN", "GRAVITY", "FORWARDED", "CACHE", "REGEX", "DENYLIST", "EXTERNAL_BLOCKED_IP",
			"EXTERNAL_BLOCKED_NULL", "EXTERNAL_BLOCKED_NXRA", "GRAVITY_CNAME", "REGEX_CNAME", "DENYLIST_CNAME",
			"RETRIED", "RETRIED_DNSSEC", "IN_PROGRESS", "DBBUSY", "SPECIAL_DOMAIN", "CACHE_STALE",
			"EXTERNAL_BLOCKED_EDE15",
		)),
		replyTypes: meter.MeasureSetCounter("queries_replies", measureFields(
			"UNKNOWN", "NODATA", "NXDOMAIN", "CNAME", "IP", "DOMAIN", "RRNAME", "SERVFAIL", "REFUSED", "NOTIMP",
			"OTHER", "DNSSEC", "NONE",
		)),
		activeClients: meter.Gauge("clients_active"),
		gravity:       meter.MeasureSetGauge("gravity", measureFields("domains_being_blocked", "last_update_seconds_ago")),
	}
}

func measureFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i].Name = name
	}
	return metrix.WithMeasureSetFields(fields...)
}
