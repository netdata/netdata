// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// https://docs.nats.io/learn/monitoring/monitoring-endpoints
const (
	urlPathHealthz  = "/healthz"
	urlPathVarz     = "/varz"
	urlPathAccstatz = "/accstatz"
	urlPathRoutez   = "/routez"
	urlPathGatewayz = "/gatewayz"
	urlPathLeafz    = "/leafz"
	urlPathJsz      = "/jsz"
)

// fetchHealthz reports whether the server passes the health check that healthz_check selects.
func (c *Collector) fetchHealthz(ctx context.Context) (bool, error) {
	var query string
	switch c.HealthzCheck {
	case "js-enabled-only", "js-server-only":
		query = web.URLQuery(c.HealthzCheck, "true")
	}

	// A server that fails the check answers with one of these codes and the usual body.
	client := web.DoHTTP(c.httpClient).OnNokCode(func(resp *http.Response) (bool, error) {
		return resp.StatusCode == http.StatusInternalServerError ||
			resp.StatusCode == http.StatusServiceUnavailable, nil
	})
	health, err := requestJSON[healthzResponse](ctx, c.RequestConfig, client, urlPathHealthz, query)
	if err != nil {
		return false, err
	}
	if health.Status == "" {
		return false, errors.New("not a NATS health response: '/healthz' returned no status")
	}
	return health.Status == "ok", nil
}

func fetchJSON[T any](ctx context.Context, c *Collector, urlPath, urlQuery string) (*T, error) {
	return requestJSON[T](ctx, c.RequestConfig, web.DoHTTP(c.httpClient), urlPath, urlQuery)
}

// requestJSON sends a GET request for urlPath of the monitoring API and decodes the JSON response. On failure it
// returns nil, never the rows decoded before a malformed one. An empty urlQuery keeps the query of the configured URL.
func requestJSON[T any](
	ctx context.Context,
	cfg web.RequestConfig,
	client *web.Client,
	urlPath, urlQuery string,
) (*T, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, cfg, urlPath)
	if err != nil {
		return nil, fmt.Errorf("create '%s' request: %w", urlPath, err)
	}
	if urlQuery != "" {
		req.URL.RawQuery = urlQuery
	}

	var result *T
	if err := client.RequestJSON(req, &result); err != nil {
		return nil, err
	}
	// JSON null decodes without an error, but says nothing about the entities that exist.
	if result == nil {
		return nil, fmt.Errorf("'%s' returned null", urlPath)
	}
	return result, nil
}
