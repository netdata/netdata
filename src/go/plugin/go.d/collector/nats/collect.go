// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type pollResult struct {
	healthy   bool
	server    *varzResponse
	accounts  []accountInfo
	routes    []routeInfo
	gateways  gatewayzResponse
	leaves    []leafInfo
	jetStream *jszResponse
}

// A health result is the first usable observation. Stop on the first failure and
// publish only the endpoints that were decoded in full before it.
func (c *Collector) poll(ctx context.Context) (*pollResult, error) {
	if c.inventory.serverID == "" {
		meta, err := fetch[serverMeta](ctx, c, urlPathVarz)
		if err != nil {
			return nil, err
		}
		c.setServerLabels(*meta)
	}
	health, err := fetch[healthzResponse](ctx, c, urlPathHealthz)
	if err != nil {
		return nil, err
	}
	if health.Status == nil {
		return nil, errors.New("healthz response missing status")
	}

	res := &pollResult{
		healthy: *health.Status == "ok",
	}
	if res.server, err = fetch[varzResponse](ctx, c, urlPathVarz); err != nil {
		return res, err
	}
	accounts, err := fetch[accstatzResponse](ctx, c, urlPathAccstatz)
	if err != nil {
		return res, err
	}
	res.accounts = accounts.AccStats

	routes, err := fetch[routezResponse](ctx, c, urlPathRoutez)
	if err != nil {
		return res, err
	}
	res.routes = routes.Routes

	gateways, err := fetch[gatewayzResponse](ctx, c, urlPathGatewayz)
	if err != nil {
		return res, err
	}
	res.gateways = *gateways

	leaves, err := fetch[leafzResponse](ctx, c, urlPathLeafz)
	if err != nil {
		return res, err
	}
	res.leaves = leaves.Leafs

	if res.jetStream, err = fetch[jszResponse](ctx, c, urlPathJsz); err != nil {
		return res, err
	}
	return res, ctx.Err()
}

func fetch[T any](ctx context.Context, c *Collector, path string) (*T, error) {
	var result *T
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, path)
	if err != nil {
		return nil, fmt.Errorf("create %s request: %w", path, err)
	}
	client := web.DoHTTP(c.httpClient)
	switch path {
	case urlPathHealthz:
		// An unhealthy server returns its status with a non-200 response.
		client.OnNokCode(func(*http.Response) (bool, error) { return true, nil })
		switch c.HealthzCheck {
		case "js-enabled-only":
			req.URL.RawQuery = urlQueryHealthzJsEnabledOnly
		case "js-server-only":
			req.URL.RawQuery = urlQueryHealthzJsServerOnly
		}
	case urlPathAccstatz:
		req.URL.RawQuery = urlQueryAccstatz
	}
	if err := client.RequestJSON(req, &result); err != nil {
		return nil, err
	}
	// A JSON null decodes without an error, but cannot confirm an empty inventory.
	if result == nil {
		return nil, fmt.Errorf("%s returned null", path)
	}
	return result, nil
}
