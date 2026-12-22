// SPDX-License-Identifier: GPL-3.0-or-later

package dnsdist

import (
	"context"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

const (
	urlPathJSONStat  = "/jsonstat"
	urlQueryJSONStat = "command=stats"
)

func (c *Collector) fetchStatistics(ctx context.Context) (*statistics, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathJSONStat)
	if err != nil {
		return nil, fmt.Errorf("create statistics request: %w", err)
	}
	req.URL.RawQuery = urlQueryJSONStat

	var stats statistics
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &stats); err != nil {
		if web.IsStatusCode(err, http.StatusUnauthorized) {
			// Only the public message stays in the log of a job that takes its API key or password from a secret
			// reference; other jobs also log the request.
			rejected := dyncfg.NewPublicError(
				"DNSdist did not accept the API key or password (HTTP 401 Unauthorized)",
				err,
			)
			return nil, fmt.Errorf("%w: %v", rejected, err)
		}
		return nil, err
	}
	return &stats, nil
}
