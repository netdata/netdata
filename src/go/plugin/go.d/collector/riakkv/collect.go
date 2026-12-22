// SPDX-License-Identifier: GPL-3.0-or-later

package riakkv

import (
	"context"
	"errors"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) getStats(ctx context.Context) (*riakStats, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return nil, err
	}

	var stats riakStats
	if err := c.client().RequestJSON(req, &stats); err != nil {
		return nil, err
	}

	if stats == (riakStats{}) {
		return nil, errors.New("no stats")
	}

	if c.metrics.stats == nil {
		c.metrics = newCollectorMetrics(c.store, &stats)
	}
	return &stats, nil
}

func (c *Collector) client() *web.Client {
	return web.DoHTTP(c.httpClient).OnNokCode(func(resp *http.Response) (bool, error) {
		if resp.StatusCode == http.StatusNotFound {
			return false, errors.New("riak_kv_stat is not enabled")
		}
		return false, nil
	})
}
