// SPDX-License-Identifier: GPL-3.0-or-later

package fluentd

import (
	"context"
	"errors"
	"fmt"
	"path"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const pluginsPath = "/api/plugins.json"

type pluginData struct {
	ID                    string `json:"plugin_id"`
	RetryCount            *int64 `json:"retry_count"`
	BufferTotalQueuedSize *int64 `json:"buffer_total_queued_size"`
	BufferQueueLength     *int64 `json:"buffer_queue_length"`
}

func (c *Collector) fetchPlugins(ctx context.Context) ([]pluginData, error) {
	cfg := c.RequestConfig.Copy()
	u, err := web.ParseURL(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("parse Fluentd URL: %w", err)
	}
	// Keep joining the decoded base path so an escaped slash remains a path separator.
	u.Path = path.Join(u.Path, pluginsPath)
	cfg.URL = u.String()

	req, err := web.NewHTTPRequest(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create Fluentd plugins request: %w", err)
	}

	var resp struct {
		Plugins []pluginData `json:"plugins"`
	}
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &resp); err != nil {
		return nil, fmt.Errorf("fetch Fluentd plugins: %w", err)
	}
	// Only a valid list, including an empty one, can age out missing plugins.
	if resp.Plugins == nil {
		return nil, errors.New("Fluentd response has no plugins list")
	}
	return resp.Plugins, nil
}
