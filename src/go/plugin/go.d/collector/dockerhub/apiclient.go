// SPDX-License-Identifier: GPL-3.0-or-later

package dockerhub

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type repository struct {
	Status      *int64    `json:"status"`
	StarCount   *int64    `json:"star_count"`
	PullCount   *int64    `json:"pull_count"`
	LastUpdated time.Time `json:"last_updated"`
}

func (c *Collector) fetchRepository(ctx context.Context, endpoint string) (*repository, error) {
	cfg := c.RequestConfig
	cfg.URL = endpoint
	req, err := web.NewHTTPRequest(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create repository request: %w", err)
	}

	var repo repository
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &repo); err != nil {
		return nil, err
	}
	if repo.LastUpdated.IsZero() {
		return nil, errors.New("missing last_updated timestamp")
	}
	return &repo, nil
}
