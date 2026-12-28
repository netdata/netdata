// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

import (
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// The query types, query statuses and reply types that the charts show, with the names that Pi-hole uses. It also reports
// BLOB replies, which no chart shows.
var (
	queryTypes = []string{
		"A", "AAAA", "ANY", "SRV", "SOA", "PTR", "TXT", "NAPTR", "MX", "DS", "RRSIG", "DNSKEY", "NS", "SVCB", "HTTPS",
		"OTHER",
	}
	queryStatuses = []string{
		"UNKNOWN", "GRAVITY", "FORWARDED", "CACHE", "REGEX", "DENYLIST", "EXTERNAL_BLOCKED_IP", "EXTERNAL_BLOCKED_NULL",
		"EXTERNAL_BLOCKED_NXRA", "GRAVITY_CNAME", "REGEX_CNAME", "DENYLIST_CNAME", "RETRIED", "RETRIED_DNSSEC",
		"IN_PROGRESS", "DBBUSY", "SPECIAL_DOMAIN", "CACHE_STALE", "EXTERNAL_BLOCKED_EDE15",
	}
	replyTypes = []string{
		"UNKNOWN", "NODATA", "NXDOMAIN", "CNAME", "IP", "DOMAIN", "RRNAME", "SERVFAIL", "REFUSED", "NOTIMP", "OTHER",
		"DNSSEC", "NONE",
	}
)

type collectorMetrics struct {
	queries               metrix.SnapshotMeasureSetCounter
	queriesPercentBlocked metrix.SnapshotGauge
	queryTypes            metrix.SnapshotMeasureSetCounter
	queryStatuses         metrix.SnapshotMeasureSetCounter
	replyTypes            metrix.SnapshotMeasureSetCounter
	activeClients         metrix.SnapshotGauge
	gravity               metrix.SnapshotMeasureSetGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")

	return collectorMetrics{
		queries: meter.MeasureSetCounter(
			"queries",
			withFields("total", "cached", "blocked", "forwarded"),
		),
		queriesPercentBlocked: meter.Gauge("queries_percent_blocked"),
		queryTypes:            meter.MeasureSetCounter("queries_types", withFields(queryTypes...)),
		queryStatuses:         meter.MeasureSetCounter("queries_status", withFields(queryStatuses...)),
		replyTypes:            meter.MeasureSetCounter("queries_replies", withFields(replyTypes...)),
		activeClients:         meter.Gauge("clients_active"),
		gravity: meter.MeasureSetGauge(
			"gravity",
			withFields("domains_being_blocked", "last_update_seconds_ago"),
		),
	}
}

func withFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i].Name = name
	}
	return metrix.WithMeasureSetFields(fields...)
}

func (m *collectorMetrics) observe(summary *summaryResponse) {
	queries := &summary.Queries

	m.queries.ObserveTotalFields(map[string]metrix.SampleValue{
		"total":     queries.Total,
		"cached":    queries.Cached,
		"blocked":   queries.Blocked,
		"forwarded": queries.Forwarded,
	})
	// The chart divides by 1000, to keep three decimal places of an integer.
	m.queriesPercentBlocked.Observe(math.Trunc(queries.PercentBlocked * 1000))
	m.queryTypes.ObserveTotalFields(selectFields(queries.Types, queryTypes))
	m.queryStatuses.ObserveTotalFields(selectFields(queries.Status, queryStatuses))
	m.replyTypes.ObserveTotalFields(selectFields(queries.Replies, replyTypes))

	m.activeClients.Observe(summary.Clients.Active)

	m.gravity.ObserveFields(map[string]metrix.SampleValue{
		"domains_being_blocked":   summary.Gravity.DomainsBeingBlocked,
		"last_update_seconds_ago": secondsSince(summary.Gravity.LastUpdate),
	})
}

// selectFields returns the counts of the given names. A count that Pi-hole does not report is zero.
func selectFields(counts map[string]float64, names []string) map[string]metrix.SampleValue {
	fields := make(map[string]metrix.SampleValue, len(names))
	for _, name := range names {
		fields[name] = counts[name]
	}
	return fields
}

// secondsSince returns NaN if the time is unknown. The chart then has a gap, and the alert on it no value.
func secondsSince(unixTime int64) metrix.SampleValue {
	if unixTime == 0 {
		return math.NaN()
	}
	return float64(time.Since(time.Unix(unixTime, 0)) / time.Second)
}
