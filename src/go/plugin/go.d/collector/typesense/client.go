// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathHealth = "/health"
	urlPathStats  = "/stats.json"

	apiKeyHeader = "X-TYPESENSE-API-KEY"
)

// fetchHealth needs no API key: Typesense answers /health to anyone. A node that is not ready, because it is still
// loading its data or its cluster has no quorum, answers with HTTP 503 and its health, such as {"ok":false}.
func (c *Collector) fetchHealth(ctx context.Context) (*healthResponse, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathHealth)
	if err != nil {
		return nil, fmt.Errorf("create health request: %w", err)
	}

	var health healthResponse
	var notReady bool
	readNotReady := func(resp *http.Response) (bool, error) {
		if resp.StatusCode != http.StatusServiceUnavailable {
			return readTypesenseError(resp)
		}
		var body struct {
			healthResponse
			Message string `json:"message"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return false, nil
		}
		if body.OK == nil {
			// The 503 of another server, such as a reverse proxy, stays a failed request.
			return false, messageError(body.Message)
		}
		health, notReady = body.healthResponse, true
		return true, nil
	}
	parse := func(body io.Reader) error {
		if notReady {
			return nil // readNotReady has decoded the body
		}
		return json.NewDecoder(body).Decode(&health)
	}
	if err := web.DoHTTP(c.httpClient).OnNokCode(readNotReady).Request(req, parse); err != nil {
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
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false, nil
	}
	return false, messageError(body.Message)
}

// messageError turns the message of a failed request into an error, or into nil if there is none.
func messageError(message string) error {
	if message == "" {
		return nil
	}
	return errors.New(message)
}
