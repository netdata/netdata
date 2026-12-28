// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// urlPathAPI returns the supported API versions. The endpoints are under /api/<version>/.
// https://nginx.org/en/docs/http/ngx_http_api_module.html#endpoints
const urlPathAPI = "/api/"

// The endpoints that have metrics.
const (
	endpointNginx             = "nginx"
	endpointConnections       = "connections"
	endpointSSL               = "ssl"
	endpointResolvers         = "resolvers"
	endpointHTTPRequests      = "http/requests"
	endpointHTTPServerZones   = "http/server_zones"
	endpointHTTPLocationZones = "http/location_zones"
	endpointHTTPUpstreams     = "http/upstreams"
	endpointHTTPCaches        = "http/caches"
	endpointStreamServerZones = "stream/server_zones"
	endpointStreamUpstreams   = "stream/upstreams"
)

// maxIdleConns is enough to keep the connections of the parallel requests of one poll. With the default of two, every
// poll would open new ones, which NGINX counts as client connections.
const maxIdleConns = 11

func newHTTPClient(ctx context.Context, cfg web.ClientConfig) (*http.Client, error) {
	if cfg.ForceHTTP2 {
		return web.NewHTTPClient(ctx, cfg) // sends parallel requests over one connection
	}
	transport, err := web.NewHTTPTransport(ctx, cfg)
	if err != nil {
		return nil, err
	}
	transport.MaxIdleConnsPerHost = maxIdleConns
	return web.NewHTTPClientWithTransport(cfg, transport), nil
}

// fetchAPIVersion returns the latest API version that NGINX supports.
func (c *Collector) fetchAPIVersion(ctx context.Context) (int, error) {
	versions, err := fetchJSON[[]int](ctx, c, urlPathAPI)
	if err != nil {
		return 0, err
	}
	if len(versions) == 0 {
		return 0, fmt.Errorf("'%s' returned no API versions", urlPathAPI)
	}
	return versions[len(versions)-1], nil
}

// fetchEndpoints returns the endpoints that NGINX lists. Old API versions do not have all of them.
func (c *Collector) fetchEndpoints(ctx context.Context) (map[string]bool, error) {
	root, err := fetchJSON[[]string](ctx, c, c.endpointPath(""))
	if err != nil {
		return nil, err
	}

	endpoints := make(map[string]bool)
	for _, name := range root {
		endpoints[name] = true
	}
	for _, parent := range []string{"http", "stream"} {
		if !slices.Contains(root, parent) {
			continue
		}
		children, err := fetchJSON[[]string](ctx, c, c.endpointPath(parent))
		if err != nil {
			return nil, err
		}
		for _, name := range children {
			endpoints[parent+"/"+name] = true
		}
	}
	return endpoints, nil
}

// fetchMetrics queries the available endpoints in parallel. An endpoint that is gone is not queried again until the
// next discovery.
func (c *Collector) fetchMetrics(ctx context.Context) *pollResult {
	var res pollResult
	queries := []struct {
		endpoint string
		fetch    func(ctx context.Context, urlPath string) error
	}{
		{endpointNginx, fetchInto(c, &res.nginx)},
		{endpointConnections, fetchInto(c, &res.connections)},
		{endpointSSL, fetchInto(c, &res.ssl)},
		{endpointHTTPRequests, fetchInto(c, &res.httpRequests)},
		{endpointHTTPServerZones, fetchInto(c, &res.httpServerZones)},
		{endpointHTTPLocationZones, fetchInto(c, &res.httpLocationZones)},
		{endpointHTTPUpstreams, fetchInto(c, &res.httpUpstreams)},
		{endpointHTTPCaches, fetchInto(c, &res.httpCaches)},
		{endpointStreamServerZones, fetchInto(c, &res.streamServerZones)},
		{endpointStreamUpstreams, fetchInto(c, &res.streamUpstreams)},
		{endpointResolvers, fetchInto(c, &res.resolverZones)},
	}

	errs := make([]error, len(queries))
	var wg sync.WaitGroup
	for i, q := range queries {
		if c.endpoints[q.endpoint] {
			wg.Go(func() { errs[i] = q.fetch(ctx, c.endpointPath(q.endpoint)) })
		}
	}
	wg.Wait()

	for i, err := range errs {
		if err == nil || ctx.Err() != nil {
			continue
		}
		endpoint := queries[i].endpoint
		if web.IsStatusCode(err, http.StatusNotFound) {
			delete(c.endpoints, endpoint)
		}
		c.Limit("nginxplus:"+endpoint, 1, time.Hour).Warning(err)
	}
	return &res
}

func (c *Collector) endpointPath(endpoint string) string {
	return path.Join(urlPathAPI, strconv.Itoa(c.apiVersion), endpoint)
}

// fetchInto returns a function that stores the decoded response in dst. On failure dst does not change: a malformed
// response never leaves the entries decoded before the error.
func fetchInto[T any](c *Collector, dst *T) func(ctx context.Context, urlPath string) error {
	return func(ctx context.Context, urlPath string) error {
		value, err := fetchJSON[T](ctx, c, urlPath)
		if err != nil {
			return err
		}
		*dst = value
		return nil
	}
}

func fetchJSON[T any](ctx context.Context, c *Collector, urlPath string) (T, error) {
	var value T
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPath)
	if err != nil {
		return value, fmt.Errorf("create '%s' request: %w", urlPath, err)
	}
	err = web.DoHTTP(c.httpClient).RequestJSON(req, &value)
	return value, err
}

// explainStatusCode adds a public message to the status codes with a known cause. A job that uses secret references
// logs only this message; other jobs also log the request.
func explainStatusCode(err error) error {
	var message string
	switch {
	case web.IsStatusCode(err, http.StatusUnauthorized):
		message = "NGINX rejected the login; check the credentials"
	case web.IsStatusCode(err, http.StatusForbidden):
		message = "NGINX denied access to the API; check the 'allow' and 'deny' rules of the API location"
	case web.IsStatusCode(err, http.StatusNotFound):
		message = "NGINX Plus API not found; check the URL and that NGINX has a location with the 'api' directive"
	default:
		return err
	}
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}
