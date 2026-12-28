// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns_recursor

import (
	"context"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// https://doc.powerdns.com/recursor/common/api/endpoint-statistics.html
const urlPathStatistics = "/api/v1/servers/localhost/statistics"

func (c *Collector) fetchStatistics(ctx context.Context) ([]statisticItem, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathStatistics)
	if err != nil {
		return nil, fmt.Errorf("create statistics request: %w", err)
	}

	var items []statisticItem
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &items); err != nil {
		return nil, explainStatusCode(err)
	}
	return items, nil
}

// explainStatusCode adds a public message to the status codes with a known cause. A job that uses secret references
// logs only this message; other jobs also log the request.
func explainStatusCode(err error) error {
	var message string
	switch {
	case web.IsStatusCode(err, http.StatusUnauthorized):
		message = "the server rejected the API key or the password (HTTP 401 Unauthorized)"
	case web.IsStatusCode(err, http.StatusNotFound):
		message = "the server has no PowerDNS Recursor statistics at the configured URL (HTTP 404 Not Found)"
	default:
		return err
	}
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}
