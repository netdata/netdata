// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns

import (
	"context"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// https://doc.powerdns.com/authoritative/http-api/statistics.html
const urlPathStatistics = "/api/v1/servers/localhost/statistics"

func (c *Collector) fetchStatistics(ctx context.Context) ([]statisticItem, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathStatistics)
	if err != nil {
		return nil, fmt.Errorf("create statistics request: %w", err)
	}
	// Without the ring buffers, which hold up to 10,000 recent query names, client addresses and log messages each.
	// PowerDNS before 4.3 ignores the parameter.
	query := req.URL.Query()
	query.Set("includerings", "false")
	req.URL.RawQuery = query.Encode()

	var items []statisticItem
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &items); err != nil {
		if web.IsStatusCode(err, http.StatusUnauthorized) {
			// Only the public message stays in the log of a job that takes its API key from a secret reference; other
			// jobs also log the request.
			rejected := dyncfg.NewPublicError("PowerDNS did not accept the API key (HTTP 401 Unauthorized)", err)
			return nil, fmt.Errorf("%w: %v", rejected, err)
		}
		return nil, err
	}
	return items, nil
}
