// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import (
	"context"
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathServerStats = "/status-json.xsl" // https://icecast.org/docs/icecast-trunk/server_stats/
)

func (c *Collector) collect(ctx context.Context, checkOnly bool) error {
	stats, err := c.queryServerStats(ctx)
	if err != nil {
		return err
	}
	if stats.IceStats == nil {
		return errors.New("unexpected response: no icestats found")
	}
	if len(stats.IceStats.Source) == 0 {
		return errors.New("no icecast sources found")
	}

	for _, src := range stats.IceStats.Source {
		if src.ServerName == "" {
			continue
		}
		source := c.trackSource(src.ServerName)
		if source == nil {
			continue
		}
		source.seen = true
		if !checkOnly {
			c.listeners.Observe(float64(src.Listeners), source.labels)
		}
	}

	for key, source := range c.sources {
		if !source.seen {
			delete(c.sources, key)
		}
		source.seen = false
	}
	if checkOnly && len(c.sources) == 0 {
		return errors.New("no metrics collected")
	}
	return nil
}

func (c *Collector) queryServerStats(ctx context.Context) (*serverStats, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathServerStats)
	if err != nil {
		return nil, err
	}

	var stats serverStats
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &stats); err != nil {
		return nil, err
	}

	return &stats, nil
}
