// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathAPIVersions          = "/api/"
	urlPathAPIEndpointsRoot     = "/api/%d"
	urlPathAPINginx             = "/api/%d/nginx"
	urlPathAPIEndpointsHTTP     = "/api/%d/http"
	urlPathAPIEndpointsStream   = "/api/%d/stream"
	urlPathAPIConnections       = "/api/%d/connections"
	urlPathAPISSL               = "/api/%d/ssl"
	urlPathAPIResolvers         = "/api/%d/resolvers"
	urlPathAPIHTTPRequests      = "/api/%d/http/requests"
	urlPathAPIHTTPServerZones   = "/api/%d/http/server_zones"
	urlPathAPIHTTPLocationZones = "/api/%d/http/location_zones"
	urlPathAPIHTTPUpstreams     = "/api/%d/http/upstreams"
	urlPathAPIHTTPCaches        = "/api/%d/http/caches"
	urlPathAPIStreamServerZones = "/api/%d/stream/server_zones"
	urlPathAPIStreamUpstreams   = "/api/%d/stream/upstreams"
)

type nginxMetrics struct {
	info              *nginxInfo
	connections       *nginxConnections
	ssl               *nginxSSL
	httpRequests      *nginxHTTPRequests
	httpServerZones   nginxHTTPServerZones
	httpLocationZones nginxHTTPLocationZones
	httpUpstreams     nginxHTTPUpstreams
	httpCaches        nginxHTTPCaches
	streamServerZones nginxStreamServerZones
	streamUpstreams   nginxStreamUpstreams
	resolvers         nginxResolvers
}

func (c *Collector) queryAPIVersion(ctx context.Context) (int64, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathAPIVersions)
	if err != nil {
		return 0, err
	}

	var versions nginxAPIVersions
	if err := c.doHTTP(req, &versions); err != nil {
		return 0, err
	}

	if len(versions) == 0 {
		return 0, fmt.Errorf("'%s' returned no data", req.URL.Redacted())
	}

	return versions[len(versions)-1], nil
}

func (c *Collector) queryAvailableEndpoints(ctx context.Context) error {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, fmt.Sprintf(urlPathAPIEndpointsRoot, c.apiVersion))
	if err != nil {
		return err
	}

	var endpoints []string
	if err := c.doHTTP(req, &endpoints); err != nil {
		return err
	}

	c.Debugf("discovered root endpoints: %v", endpoints)
	var hasHTTP, hasStream bool
	for _, v := range endpoints {
		switch v {
		case "nginx":
			c.endpoints.nginx = true
		case "connections":
			c.endpoints.connections = true
		case "ssl":
			c.endpoints.ssl = true
		case "resolvers":
			c.endpoints.resolvers = true
		case "http":
			hasHTTP = true
		case "stream":
			hasStream = true
		}
	}

	if hasHTTP {
		endpoints = endpoints[:0]
		req, err = web.NewHTTPRequestWithPath(ctx, c.RequestConfig, fmt.Sprintf(urlPathAPIEndpointsHTTP, c.apiVersion))
		if err != nil {
			return err
		}

		if err := c.doHTTP(req, &endpoints); err != nil {
			return err
		}

		c.Debugf("discovered http endpoints: %v", endpoints)
		for _, v := range endpoints {
			switch v {
			case "requests":
				c.endpoints.httpRequest = true
			case "server_zones":
				c.endpoints.httpServerZones = true
			case "location_zones":
				c.endpoints.httpLocationZones = true
			case "caches":
				c.endpoints.httpCaches = true
			case "upstreams":
				c.endpoints.httpUpstreams = true
			}
		}
	}

	if hasStream {
		endpoints = endpoints[:0]
		req, err = web.NewHTTPRequestWithPath(ctx, c.RequestConfig, fmt.Sprintf(urlPathAPIEndpointsStream, c.apiVersion))
		if err != nil {
			return err
		}

		if err := c.doHTTP(req, &endpoints); err != nil {
			return err
		}

		c.Debugf("discovered stream endpoints: %v", endpoints)
		for _, v := range endpoints {
			switch v {
			case "server_zones":
				c.endpoints.streamServerZones = true
			case "upstreams":
				c.endpoints.streamUpstreams = true
			}
		}
	}

	return nil
}

func (c *Collector) queryMetrics(ctx context.Context) *nginxMetrics {
	var wg sync.WaitGroup
	var ms nginxMetrics
	ep := &c.endpoints
	queryEndpoint(ctx, c, &wg, urlPathAPINginx, &ep.nginx, &ms.info)
	queryEndpoint(ctx, c, &wg, urlPathAPIConnections, &ep.connections, &ms.connections)
	queryEndpoint(ctx, c, &wg, urlPathAPISSL, &ep.ssl, &ms.ssl)
	queryEndpoint(ctx, c, &wg, urlPathAPIHTTPRequests, &ep.httpRequest, &ms.httpRequests)
	queryEndpoint(ctx, c, &wg, urlPathAPIHTTPServerZones, &ep.httpServerZones, &ms.httpServerZones)
	queryEndpoint(ctx, c, &wg, urlPathAPIHTTPLocationZones, &ep.httpLocationZones, &ms.httpLocationZones)
	queryEndpoint(ctx, c, &wg, urlPathAPIHTTPUpstreams, &ep.httpUpstreams, &ms.httpUpstreams)
	queryEndpoint(ctx, c, &wg, urlPathAPIHTTPCaches, &ep.httpCaches, &ms.httpCaches)
	queryEndpoint(ctx, c, &wg, urlPathAPIStreamServerZones, &ep.streamServerZones, &ms.streamServerZones)
	queryEndpoint(ctx, c, &wg, urlPathAPIStreamUpstreams, &ep.streamUpstreams, &ms.streamUpstreams)
	queryEndpoint(ctx, c, &wg, urlPathAPIResolvers, &ep.resolvers, &ms.resolvers)
	wg.Wait()
	return &ms
}

// Each request owns a distinct endpoint flag and result. Only publish a fully
// decoded response, as a JSON error may leave a partially populated map.
func queryEndpoint[T any](ctx context.Context, c *Collector, wg *sync.WaitGroup, path string, enabled *bool, dst *T) {
	if !*enabled {
		return
	}
	wg.Go(func() {
		endpoint := fmt.Sprintf(path, c.apiVersion)
		req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, endpoint)
		var value T
		if err == nil {
			err = c.doHTTP(req, &value)
		}
		if err == nil {
			*dst = value
			return
		}
		if errors.Is(err, errPathNotFound) {
			*enabled = false
		}
		if ctx.Err() == nil {
			c.Limit("nginxplus:"+path, 1, time.Hour).Warningf("query %s: %v", endpoint, err)
		}
	})
}

var errPathNotFound = errors.New("path not found")

func (c *Collector) doHTTP(req *http.Request, dst any) error {
	c.Debugf("executing %s '%s'", req.Method, req.URL.Redacted())

	cl := web.DoHTTP(c.httpClient).OnNokCode(func(resp *http.Response) (bool, error) {
		if resp.StatusCode == http.StatusNotFound {
			return false, errPathNotFound
		}
		return false, nil
	})

	return cl.RequestJSON(req, dst)
}

func (n *nginxMetrics) empty() bool {
	return n.info == nil && n.connections == nil && n.ssl == nil && n.httpRequests == nil &&
		len(n.httpServerZones) == 0 && len(n.httpLocationZones) == 0 && len(n.httpUpstreams) == 0 && len(n.httpCaches) == 0 &&
		len(n.streamServerZones) == 0 && len(n.streamUpstreams) == 0 && len(n.resolvers) == 0
}
