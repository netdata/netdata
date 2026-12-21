// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) collect(ctx context.Context) error {
	stats, err := c.fetchServerStats(ctx)
	if err != nil {
		return err
	}

	c.metrics.server.observe(stats)
	for name, view := range stats.Views {
		if name != "" && c.viewSelector.MatchString(name) {
			c.metrics.view.observe(name, view.Resolver, stats.zeros)
		}
	}
	return nil
}

// fetchServerStats reads one snapshot of the server and all its views.
func (c *Collector) fetchServerStats(ctx context.Context) (*serverStats, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, "/server")
	if err != nil {
		return nil, fmt.Errorf("create BIND statistics request: %w", err)
	}

	stats, err := c.readStats(c.httpClient, req)
	if err != nil {
		return nil, fmt.Errorf("read BIND server statistics: %w", err)
	}
	// Both formats report all opcodes even before the first DNS request.
	if _, ok := stats.OpCodes["QUERY"]; !ok {
		return nil, errors.New("BIND server statistics are missing the QUERY opcode")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return stats, nil
}
