// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type snapshot struct {
	global  maxscaleGlobalResponse
	threads maxscaleThreadsResponse
}

func (c *Collector) fetch(ctx context.Context) (*snapshot, error) {
	var data snapshot
	if err := c.request(ctx, "/maxscale", &data.global); err != nil {
		return nil, err
	}
	if data.global.Data == nil {
		return nil, errors.New("invalid /maxscale response: missing expected MaxScale data")
	}
	if err := c.request(ctx, "/maxscale/threads", &data.threads); err != nil {
		return nil, err
	}
	var servers serversResponse
	if err := c.request(ctx, "/servers", &servers); err != nil {
		return nil, err
	}
	c.servers = c.selectServers(servers.Data)
	return &data, nil
}

func (c *Collector) request(ctx context.Context, path string, dst any) error {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, path)
	if err != nil {
		return fmt.Errorf("create %s request: %w", path, err)
	}
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, dst); err != nil {
		return fmt.Errorf("query %s: %w", path, err)
	}
	return nil
}

type selectedServer struct {
	server
	labels metrix.LabelSet
}

// Match chartengine's instance suffix so db.one and db_one never contribute to the same chart.
var serverChartID = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

func (c *Collector) selectServers(servers []server) map[string]selectedServer {
	selected := make(map[string]selectedServer, len(servers))
	for _, srv := range servers {
		if srv.ID == "" {
			continue
		}
		key := serverChartID.Replace(srv.ID)
		previous := c.servers[key]
		if other, ok := selected[key]; ok && other.ID != srv.ID {
			c.Limit("maxscale:server-chart-collision", 1, time.Hour).
				Warningf("servers %q and %q share a chart ID, reporting only one", other.ID, srv.ID)
			// Keep the first server until it disappears, even if the API changes the order.
			if previous.ID != srv.ID {
				continue
			}
		}

		labels := previous.labels
		if previous.ID != srv.ID || previous.Attrs.Params != srv.Attrs.Params {
			labels = c.metrics.serverLabels(srv)
		}
		selected[key] = selectedServer{server: srv, labels: labels}
	}
	return selected
}
