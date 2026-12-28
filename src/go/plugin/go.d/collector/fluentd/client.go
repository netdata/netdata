// SPDX-License-Identifier: GPL-3.0-or-later

package fluentd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

const urlPathPlugins = "/api/plugins.json"

var (
	errNotMonitorAgent = errors.New("the response has no list of plugins, so it is not from the Fluentd monitor_agent")
	errNoPluginMetrics = errors.New("Fluentd reports no retry count or buffer for the selected plugins")
)

type (
	pluginsResponse struct {
		Plugins []pluginStats `json:"plugins"`
	}
	// pluginStats has only the metrics that Fluentd reports for the plugin: inputs have none, and only buffered
	// outputs have the buffer metrics.
	pluginStats struct {
		ID                    string `json:"plugin_id"`
		RetryCount            *int64 `json:"retry_count"`
		BufferQueueLength     *int64 `json:"buffer_queue_length"`
		BufferTotalQueuedSize *int64 `json:"buffer_total_queued_size"`
	}
)

func (p *pluginStats) hasMetrics() bool {
	return p.RetryCount != nil || p.BufferQueueLength != nil || p.BufferTotalQueuedSize != nil
}

func (c *Collector) fetchPlugins(ctx context.Context) ([]pluginStats, error) {
	req, err := c.newPluginsRequest(ctx)
	if err != nil {
		return nil, fmt.Errorf("create plugins request: %w", err)
	}

	var resp pluginsResponse
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &resp); err != nil {
		return nil, err
	}
	// An empty list is valid: it retires the dimensions of the plugins that are gone.
	if resp.Plugins == nil {
		return nil, publicError(errNotMonitorAgent)
	}
	return resp.Plugins, nil
}

func (c *Collector) newPluginsRequest(ctx context.Context) (*http.Request, error) {
	cfg := c.RequestConfig.Copy()
	u, err := web.ParseURL(cfg.URL)
	if err != nil {
		return nil, err
	}
	// Joining the decoded path, unlike web.NewHTTPRequestWithPath, keeps sending an escaped slash as a separator.
	u.Path = path.Join(u.Path, urlPathPlugins)
	cfg.URL = u.String()

	return web.NewHTTPRequest(ctx, cfg)
}

// publicError keeps the message of an error visible for jobs that use secret references.
func publicError(err error) error { return dyncfg.NewPublicError(err.Error(), err) }
