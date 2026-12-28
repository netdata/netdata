// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"
)

const discoveryInterval = time.Minute

// pollResult holds the answers of one poll. The answer of an endpoint that failed or was not queried is nil.
type pollResult struct {
	nginx             *nginxInfo
	connections       *connections
	ssl               *ssl
	httpRequests      *httpRequests
	httpServerZones   map[string]httpServerZone
	httpLocationZones map[string]httpZone
	httpUpstreams     map[string]httpUpstream
	httpCaches        map[string]httpCache
	streamServerZones map[string]streamServerZone
	streamUpstreams   map[string]streamUpstream
	resolverZones     map[string]resolverZone
}

func (r *pollResult) empty() bool {
	return r.nginx == nil && r.connections == nil && r.ssl == nil && r.httpRequests == nil &&
		len(r.httpServerZones) == 0 && len(r.httpLocationZones) == 0 &&
		len(r.httpUpstreams) == 0 && len(r.httpCaches) == 0 &&
		len(r.streamServerZones) == 0 && len(r.streamUpstreams) == 0 &&
		len(r.resolverZones) == 0
}

// readSnapshot reads every available endpoint. It succeeds if at least one of them returned data.
func (c *Collector) readSnapshot(ctx context.Context) (*pollResult, error) {
	if err := c.discover(ctx); err != nil {
		return nil, explainStatusCode(err)
	}

	res := c.fetchMetrics(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if res.empty() {
		return nil, errors.New("no metrics collected")
	}
	return res, nil
}

// discover selects the API version once, and looks for available endpoints every minute. A failure fails only this
// poll: until the next attempt, the following ones use the endpoints that are already known.
func (c *Collector) discover(ctx context.Context) error {
	if c.apiVersion == 0 {
		version, err := c.fetchAPIVersion(ctx)
		if err != nil {
			return err
		}
		c.apiVersion = version
	}

	now := time.Now()
	if now.Sub(c.discoveredAt) <= discoveryInterval {
		return nil
	}
	c.discoveredAt = now

	endpoints, err := c.fetchEndpoints(ctx)
	if err != nil {
		return err
	}
	c.Debugf("discovered endpoints: %v", slices.Sorted(maps.Keys(endpoints)))
	c.endpoints = endpoints
	return nil
}
