// SPDX-License-Identifier: GPL-3.0-or-later

package rspamd

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// Keep the controller's response types even for uncharted fields so malformed
// responses still fail detection and collection.
type rspamdStats struct {
	Scanned            *int64 `json:"scanned"`
	Learned            *int64 `json:"learned"`
	HamCount           int64  `json:"ham_count"`
	SpamCount          int64  `json:"spam_count"`
	Connections        int64  `json:"connections"`
	ControlConnections int64  `json:"control_connections"`
	Actions            struct {
		Reject           int64 `json:"reject"`
		SoftReject       int64 `json:"soft reject"`
		RewriteSubject   int64 `json:"rewrite subject"`
		AddHeader        int64 `json:"add header"`
		Greylist         int64 `json:"greylist"`
		Custom           int64 `json:"custom"`
		Discard          int64 `json:"discard"`
		Quarantine       int64 `json:"quarantine"`
		NoAction         int64 `json:"no action"`
		InvalidMaxAction int64 `json:"invalid max action"`
		UnknownAction    int64 `json:"unknown action"`
	} `json:"actions"`

	Version     string           `json:"version"`
	ConfigID    string           `json:"config_id"`
	ScanTimes   []float64        `json:"scan_times"`
	FuzzyHashes map[string]int64 `json:"fuzzy_hashes"`
}

func (c *Collector) queryRspamdStats(ctx context.Context) (*rspamdStats, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, "/stat")
	if err != nil {
		return nil, fmt.Errorf("create /stat request: %w", err)
	}

	var stats rspamdStats
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &stats); err != nil {
		return nil, err
	}

	if stats.Scanned == nil || stats.Learned == nil {
		return nil, fmt.Errorf("unexpected response: not rspamd data")
	}

	return &stats, nil
}
