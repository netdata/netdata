// SPDX-License-Identifier: GPL-3.0-or-later

package riakkv

import (
	"context"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// fetchStats returns the /stats response of Riak
// (https://docs.riak.com/riak/kv/latest/developing/api/http/status/): numbers, strings and lists by name.
func (c *Collector) fetchStats(ctx context.Context) (map[string]any, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return nil, fmt.Errorf("create statistics request: %w", err)
	}

	var response map[string]any
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &response); err != nil {
		return nil, explainStatusCode(err)
	}
	return response, nil
}

// explainStatusCode adds a public message to the status codes with a known cause. A job that uses secret references
// logs only this message; other jobs also log the request.
func explainStatusCode(err error) error {
	var message string
	switch {
	case web.IsStatusCode(err, http.StatusUnauthorized):
		message = "Riak, or a proxy in front of it, rejected the login (HTTP 401 Unauthorized)"
	case web.IsStatusCode(err, http.StatusNotFound):
		message = "the server has no Riak KV statistics at the configured URL (HTTP 404 Not Found)"
	case web.IsStatusCode(err, http.StatusUpgradeRequired):
		message = "Riak requires HTTPS for this request (HTTP 426 Upgrade Required)"
	default:
		return err
	}
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}
