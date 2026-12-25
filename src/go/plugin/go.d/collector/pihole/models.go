// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

// The responses have more fields. These are the ones that the collector uses.

// authResponse is the reply of /api/auth to a login and to a session check.
type authResponse struct {
	Session struct {
		Valid bool   `json:"valid"`
		ID    string `json:"sid"` // empty if Pi-hole has no password
	} `json:"session"`
}

// summaryResponse is the reply of /api/stats/summary. The queries are those of the last 24 hours.
type summaryResponse struct {
	Queries struct {
		Total          float64            `json:"total"`
		Blocked        float64            `json:"blocked"`
		PercentBlocked float64            `json:"percent_blocked"`
		Forwarded      float64            `json:"forwarded"`
		Cached         float64            `json:"cached"` // answered from the cache or the local configuration
		Types          map[string]float64 `json:"types"`
		Status         map[string]float64 `json:"status"`
		Replies        map[string]float64 `json:"replies"`
	} `json:"queries"`
	Clients struct {
		Active float64 `json:"active"` // seen in the last 24 hours
	} `json:"clients"`
	Gravity struct {
		DomainsBeingBlocked float64 `json:"domains_being_blocked"`
		LastUpdate          int64   `json:"last_update"` // Unix time, 0 if unknown
	} `json:"gravity"`
	Took *float64 `json:"took"` // in every reply of the Pi-hole API
}

// errorResponse is the reason that Pi-hole gives for an unsuccessful request.
type errorResponse struct {
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
	Session struct {
		Message string `json:"message"`
	} `json:"session"`
}
