// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

import (
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) observe(summary *ftlAPIStatsSummaryResponse) {
	q := &summary.Queries
	m.queries.ObserveTotalFields(map[string]metrix.SampleValue{
		"total":     float64(q.Total),
		"cached":    float64(q.Cached),
		"blocked":   q.Blocked,
		"forwarded": float64(q.Forwarded),
	})
	// The chart uses integer thousandths of a percent.
	m.percentBlocked.Observe(float64(int64(q.PercentBlocked * 1000)))
	m.queryTypes.ObserveTotalFields(map[string]metrix.SampleValue{
		"A":      float64(q.Types.A),
		"AAAA":   float64(q.Types.AAAA),
		"ANY":    float64(q.Types.ANY),
		"SRV":    float64(q.Types.SRV),
		"SOA":    float64(q.Types.SOA),
		"PTR":    float64(q.Types.PTR),
		"TXT":    float64(q.Types.TXT),
		"NAPTR":  float64(q.Types.NAPTR),
		"MX":     float64(q.Types.MX),
		"DS":     float64(q.Types.DS),
		"RRSIG":  float64(q.Types.RRSIG),
		"DNSKEY": float64(q.Types.DNSKEY),
		"NS":     float64(q.Types.NS),
		"SVCB":   float64(q.Types.SVCB),
		"HTTPS":  float64(q.Types.HTTPS),
		"OTHER":  float64(q.Types.OTHER),
	})
	m.queryStatus.ObserveTotalFields(map[string]metrix.SampleValue{
		"UNKNOWN":                float64(q.Status.Unknown),
		"GRAVITY":                float64(q.Status.Gravity),
		"FORWARDED":              float64(q.Status.Forwarded),
		"CACHE":                  float64(q.Status.Cache),
		"REGEX":                  float64(q.Status.Regex),
		"DENYLIST":               float64(q.Status.DenyList),
		"EXTERNAL_BLOCKED_IP":    float64(q.Status.ExternalBlockedIP),
		"EXTERNAL_BLOCKED_NULL":  float64(q.Status.ExternalBlockedNull),
		"EXTERNAL_BLOCKED_NXRA":  float64(q.Status.ExternalBlockedNxra),
		"GRAVITY_CNAME":          float64(q.Status.GravityCname),
		"REGEX_CNAME":            float64(q.Status.RegexCname),
		"DENYLIST_CNAME":         float64(q.Status.DenyListCname),
		"RETRIED":                float64(q.Status.Retried),
		"RETRIED_DNSSEC":         float64(q.Status.RetriedDnssec),
		"IN_PROGRESS":            float64(q.Status.InProgress),
		"DBBUSY":                 float64(q.Status.Dbbusy),
		"SPECIAL_DOMAIN":         float64(q.Status.SpecialDomain),
		"CACHE_STALE":            float64(q.Status.CacheStale),
		"EXTERNAL_BLOCKED_EDE15": float64(q.Status.ExternalBlockedEde15),
	})
	m.replyTypes.ObserveTotalFields(map[string]metrix.SampleValue{
		"UNKNOWN":  float64(q.Replies.UNKNOWN),
		"NODATA":   float64(q.Replies.NODATA),
		"NXDOMAIN": float64(q.Replies.NXDOMAIN),
		"CNAME":    float64(q.Replies.CNAME),
		"IP":       float64(q.Replies.IP),
		"DOMAIN":   float64(q.Replies.DOMAIN),
		"RRNAME":   float64(q.Replies.RRNAME),
		"SERVFAIL": float64(q.Replies.SERVFAIL),
		"REFUSED":  float64(q.Replies.REFUSED),
		"NOTIMP":   float64(q.Replies.NOTIMP),
		"OTHER":    float64(q.Replies.OTHER),
		"DNSSEC":   float64(q.Replies.DNSSEC),
		"NONE":     float64(q.Replies.NONE),
	})

	m.activeClients.Observe(float64(summary.Clients.Active))

	// FTL reports zero when the update time is unknown. Keep the chart and its alert input as a gap.
	age := math.NaN()
	if updated := summary.Gravity.LastUpdate; updated != 0 {
		age = float64(time.Since(time.Unix(updated, 0)) / time.Second)
	}
	m.gravity.ObserveFields(map[string]metrix.SampleValue{
		"domains_being_blocked":   float64(summary.Gravity.DomainsBeingBlocked),
		"last_update_seconds_ago": age,
	})
}
