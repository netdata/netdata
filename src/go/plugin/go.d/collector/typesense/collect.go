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

type scrapeResult struct {
	health healthResponse
	stats  statsResponse
}

// https://typesense.org/docs/27.0/api/cluster-operations.html#health
type healthResponse struct {
	OK            *bool  `json:"ok"`
	ResourceError string `json:"resource_error"`
}

// https://typesense.org/docs/27.0/api/cluster-operations.html#api-stats
type statsResponse struct {
	DeleteLatencyMs             float64 `json:"delete_latency_ms"`
	DeleteRequestsPerSecond     float64 `json:"delete_requests_per_second"`
	ImportLatencyMs             float64 `json:"import_latency_ms"`
	ImportRequestsPerSecond     float64 `json:"import_requests_per_second"`
	OverloadedRequestsPerSecond float64 `json:"overloaded_requests_per_second"`
	PendingWriteBatches         float64 `json:"pending_write_batches"`
	SearchLatencyMs             float64 `json:"search_latency_ms"`
	SearchRequestsPerSecond     float64 `json:"search_requests_per_second"`
	TotalRequestsPerSecond      float64 `json:"total_requests_per_second"`
	WriteLatencyMs              float64 `json:"write_latency_ms"`
	WriteRequestsPerSecond      float64 `json:"write_requests_per_second"`
}

func (c *Collector) scrape(ctx context.Context) (*scrapeResult, error) {
	var res scrapeResult
	if err := c.collectHealth(ctx, &res.health); err != nil {
		return nil, err
	}
	if c.APIKey != "" && !c.statsDisabled {
		if err := c.collectStats(ctx, &res.stats); err != nil {
			return nil, err
		}
	}
	return &res, ctx.Err()
}

func (c *Collector) collectHealth(ctx context.Context, health *healthResponse) error {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, "/health")
	if err != nil {
		return fmt.Errorf("creating health request: %w", err)
	}

	if err := c.client().RequestJSON(req, health); err != nil {
		return fmt.Errorf("collect health: %w", err)
	}
	if health.OK == nil {
		return errors.New("unexpected response: no health status found")
	}
	return nil
}

func (c *Collector) collectStats(ctx context.Context, stats *statsResponse) error {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, "/stats.json")
	if err != nil {
		return fmt.Errorf("creating stats request: %w", err)
	}
	req.Header.Set("X-TYPESENSE-API-KEY", c.APIKey)

	if err := c.client().RequestJSON(req, stats); err != nil {
		if !web.IsStatusCode(err, http.StatusUnauthorized) {
			return fmt.Errorf("collect stats: %w", err)
		}
		c.statsDisabled = true
		c.Warning(err)
		return nil
	}

	// A successful probe also establishes the stats charts for the first scheduled poll.
	c.statsSeen = true
	return nil
}

func (c *Collector) client() *web.Client {
	return web.DoHTTP(c.httpClient).OnNokCode(func(resp *http.Response) (bool, error) {
		var msg struct {
			Msg string `json:"message"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&msg); err == nil && msg.Msg != "" {
			return false, fmt.Errorf("msg: '%s'", msg.Msg)
		}
		return false, nil
	})
}
