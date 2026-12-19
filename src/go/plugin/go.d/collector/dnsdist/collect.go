// SPDX-License-Identifier: GPL-3.0-or-later

package dnsdist

import (
	"context"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) scrapeStatistics(ctx context.Context) (*statistics, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, "/jsonstat")
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery = "command=stats"

	var stats statistics
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &stats); err != nil {
		return nil, err
	}
	return &stats, nil
}
