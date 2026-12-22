// SPDX-License-Identifier: GPL-3.0-or-later

package rspamd

// statResponse is the part of the /stat response that the charts show. The counts are totals since the last reset of the
// Rspamd statistics.
type statResponse struct {
	// Every Rspamd version sends Scanned and Learned. A response without them comes from another server.
	Scanned            *int64       `json:"scanned"`
	Learned            *int64       `json:"learned"`
	HamCount           int64        `json:"ham_count"`
	SpamCount          int64        `json:"spam_count"`
	Connections        int64        `json:"connections"`
	ControlConnections int64        `json:"control_connections"`
	Actions            actionCounts `json:"actions"`
}

type actionCounts struct {
	Reject         int64 `json:"reject"`
	SoftReject     int64 `json:"soft reject"`
	RewriteSubject int64 `json:"rewrite subject"`
	AddHeader      int64 `json:"add header"`
	Greylist       int64 `json:"greylist"`
	NoAction       int64 `json:"no action"`

	// Rspamd has these actions but does not count them, so they are missing from the response and stay zero.
	Custom     int64 `json:"custom"`
	Discard    int64 `json:"discard"`
	Quarantine int64 `json:"quarantine"`
}
