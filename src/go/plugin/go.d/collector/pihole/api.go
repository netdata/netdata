// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

const (
	// Version 6 (https://ftl.pi-hole.net/master/docs/)
	urlPathAPIAuth         = "/api/auth"
	urlPathAPIStatsSummary = "/api/stats/summary"
)

type ftlAPIAuthResponse struct {
	Session struct {
		Valid    bool   `json:"valid"`
		Sid      string `json:"sid"`
		Csrf     string `json:"csrf"`
		Validity int64  `json:"validity"`
		Message  string `json:"message"`
	}
}

// https://github.com/pi-hole/FTL/blob/master/src/api/stats.c#L113
type ftlAPIStatsSummaryResponse struct {
	Queries struct {
		Total          int64   `json:"total"`           // Total number of queries
		Blocked        float64 `json:"blocked"`         // Number of blocked queries
		PercentBlocked float64 `json:"percent_blocked"` // Percent of blocked queries
		UniqueDomains  int64   `json:"unique_domains"`  // Number of unique domains FTL knows
		Forwarded      int64   `json:"forwarded"`       // Number of queries that have been forwarded upstream
		Cached         int64   `json:"cached"`          // Number of queries replied to from cache or local configuration
		Frequency      float64 `json:"frequency"`       // Average number of queries per second
		Types          struct {
			A      int64 `json:"A"`
			AAAA   int64 `json:"AAAA"`
			ANY    int64 `json:"ANY"`
			SRV    int64 `json:"SRV"`
			SOA    int64 `json:"SOA"`
			PTR    int64 `json:"PTR"`
			TXT    int64 `json:"TXT"`
			NAPTR  int64 `json:"NAPTR"`
			MX     int64 `json:"MX"`
			DS     int64 `json:"DS"`
			RRSIG  int64 `json:"RRSIG"`
			DNSKEY int64 `json:"DNSKEY"`
			NS     int64 `json:"NS"`
			SVCB   int64 `json:"SVCB"`
			HTTPS  int64 `json:"HTTPS"`
			OTHER  int64 `json:"OTHER"` // Queries of remaining types
		} `json:"types"` // Number of individual queries
		Status struct {
			Unknown              int64 `json:"UNKNOWN"`
			Gravity              int64 `json:"GRAVITY"`
			Forwarded            int64 `json:"FORWARDED"`
			Cache                int64 `json:"CACHE"`
			Regex                int64 `json:"REGEX"`
			DenyList             int64 `json:"DENYLIST"`
			ExternalBlockedIP    int64 `json:"EXTERNAL_BLOCKED_IP"`
			ExternalBlockedNull  int64 `json:"EXTERNAL_BLOCKED_NULL"`
			ExternalBlockedNxra  int64 `json:"EXTERNAL_BLOCKED_NXRA"`
			GravityCname         int64 `json:"GRAVITY_CNAME"`
			RegexCname           int64 `json:"REGEX_CNAME"`
			DenyListCname        int64 `json:"DENYLIST_CNAME"`
			Retried              int64 `json:"RETRIED"`
			RetriedDnssec        int64 `json:"RETRIED_DNSSEC"`
			InProgress           int64 `json:"IN_PROGRESS"`
			Dbbusy               int64 `json:"DBBUSY"`
			SpecialDomain        int64 `json:"SPECIAL_DOMAIN"`
			CacheStale           int64 `json:"CACHE_STALE"`
			ExternalBlockedEde15 int64 `json:"EXTERNAL_BLOCKED_EDE15"`
		} `json:"status"` // Number of individual queries (by status)
		Replies struct {
			UNKNOWN  int64 `json:"UNKNOWN"`
			NODATA   int64 `json:"NODATA"`
			NXDOMAIN int64 `json:"NXDOMAIN"`
			CNAME    int64 `json:"CNAME"`
			IP       int64 `json:"IP"`
			DOMAIN   int64 `json:"DOMAIN"`
			RRNAME   int64 `json:"RRNAME"`
			SERVFAIL int64 `json:"SERVFAIL"`
			REFUSED  int64 `json:"REFUSED"`
			NOTIMP   int64 `json:"NOTIMP"`
			OTHER    int64 `json:"OTHER"`
			DNSSEC   int64 `json:"DNSSEC"`
			NONE     int64 `json:"NONE"`
			BLOB     int64 `json:"BLOB"`
		} `json:"replies"` // Number of individual replies
	} `json:"queries"`
	Clients struct {
		Active int64 `json:"active"` // Number of active clients (seen in the last 24 hours)
		Total  int64 `json:"total"`  // Total number of clients seen by FTL
	} `json:"clients"`
	Gravity struct {
		DomainsBeingBlocked int64 `json:"domains_being_blocked"` // Number of domain on your Pi-hole's gravity list
		LastUpdate          int64 `json:"last_update"`           // Unix timestamp of last gravity update (may be `0` if unknown)
	} `json:"gravity"`
	Took *float64 `json:"took"` // Time in seconds it took to process the request
}
