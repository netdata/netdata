// SPDX-License-Identifier: GPL-3.0-or-later

package logstash

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const urlPathNodeStats = "/_node/stats"

func (c *Collector) fetchNodeStats(ctx context.Context) (*nodeStats, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathNodeStats)
	if err != nil {
		return nil, fmt.Errorf("create node stats request: %w", err)
	}

	var stats nodeStats
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &stats); err != nil {
		return nil, err
	}
	return &stats, nil
}
