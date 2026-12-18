// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathHealth = "/health"
	urlPathStats  = "/stats.json"

	apiKeyHeader = "X-TYPESENSE-API-KEY"
)

// fetchHealth needs no API key: Typesense answers /health to anyone.
func (c *Collector) fetchHealth(ctx context.Context) (*healthResponse, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathHealth)
	if err != nil {
		return nil, fmt.Errorf("create health request: %w", err)
	}

	var health healthResponse
	if err := c.doJSON(req, &health); err != nil {
		return nil, fmt.Errorf("request health: %w", err)
	}
	if health.OK == nil {
		return nil, fmt.Errorf("'%s' returned no 'ok' field", req.URL.Redacted())
	}
	return &health, nil
}

func (c *Collector) fetchStats(ctx context.Context) (*statsResponse, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathStats)
	if err != nil {
		return nil, fmt.Errorf("create stats request: %w", err)
	}
	req.Header.Set(apiKeyHeader, c.APIKey)

	var stats statsResponse
	if err := c.doJSON(req, &stats); err != nil {
		return nil, fmt.Errorf("request stats: %w", err)
	}
	return &stats, nil
}

func (c *Collector) doJSON(req *http.Request, dst any) error {
	return web.DoHTTP(c.httpClient).OnNokCode(readTypesenseError).RequestJSON(req, dst)
}

// readTypesenseError adds the message that Typesense gives in the body of a failed request, such as
// {"message": "Forbidden - a valid `x-typesense-api-key` header must be sent."}, to the error.
func readTypesenseError(resp *http.Response) (bool, error) {
	var body struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err == nil && body.Message != "" {
		return false, errors.New(body.Message)
	}
	return false, nil
}
