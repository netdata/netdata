// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

import (
	"context"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

type scrapeResult struct {
	health *healthResponse
	// stats is nil when the job has no API key or Typesense rejected it.
	stats *statsResponse
}

func (c *Collector) scrape(ctx context.Context) (*scrapeResult, error) {
	health, err := c.fetchHealth(ctx)
	if err != nil {
		return nil, err
	}
	res := &scrapeResult{
		health: health,
	}

	if c.APIKey != "" && !c.apiKeyRejected {
		stats, err := c.fetchStats(ctx)
		switch {
		case web.IsStatusCode(err, http.StatusUnauthorized) && !*health.OK:
			// A starting node can reject a valid key until it has loaded its keys, so try again next time.
			c.Debugf("Typesense is not ready and rejected the API key: %v", err)
		case web.IsStatusCode(err, http.StatusUnauthorized):
			// A wrong key stays wrong until the job restarts with another one.
			c.apiKeyRejected = true
			// The public part stays in the log of a job that takes its key from a secret reference.
			rejected := dyncfg.NewPublicError("Typesense rejected the API key, collecting the health status only", err)
			c.Warningf("%v: %v", rejected, err)
		case err != nil:
			return nil, err
		default:
			// A successful Check also makes the stats charts appear with the first collection.
			c.statsSeen = true
			res.stats = stats
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return res, nil
}
