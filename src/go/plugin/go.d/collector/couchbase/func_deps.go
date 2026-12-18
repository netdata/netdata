// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import (
	"context"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/couchbase/couchbasefunc"
)

func (c *Collector) newFuncRouter() funcapi.MethodHandler {
	cfg := c.Functions
	cfg.Timeout = c.Timeout
	deps := funcDeps{
		client:   c.httpClient,
		request:  c.RequestConfig,
		queryURL: c.QueryURL,
	}
	return couchbasefunc.NewRouter(deps, cfg)
}

// funcDeps sends the N1QL statements of the Functions to the Query service, with the HTTP client, credentials and
// headers of the job.
type funcDeps struct {
	client   *http.Client
	request  web.RequestConfig
	queryURL string
}

// Query decodes the reply of the Query service into dest, also one with an error status: the service says in it why
// the statement failed.
func (d funcDeps) Query(ctx context.Context, statement string, dest any) error {
	req, err := d.newQueryRequest(ctx, statement)
	if err != nil {
		return err
	}
	return web.DoHTTP(d.client).OnNokCode(isJSONResponse).RequestJSON(req, dest)
}

func isJSONResponse(resp *http.Response) (bool, error) {
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return mediaType == "application/json", nil
}

// newQueryRequest returns a POST of the statement to the Query service REST API. It changes a copy of the job's
// request settings, so its content type does not reach the bucket requests.
func (d funcDeps) newQueryRequest(ctx context.Context, statement string) (*http.Request, error) {
	serviceURL, err := d.queryServiceURL()
	if err != nil {
		return nil, err
	}
	serviceURL.Path = path.Join(serviceURL.Path, "/query/service")

	cfg := d.request.Copy()
	cfg.URL = serviceURL.String()
	cfg.Method = http.MethodPost
	cfg.Body = url.Values{
		"statement": {statement},
	}.Encode()
	if cfg.Headers == nil {
		cfg.Headers = map[string]string{}
	}
	cfg.Headers["Content-Type"] = "application/x-www-form-urlencoded"
	return web.NewHTTPRequest(ctx, cfg)
}

// queryServicePorts are the ports of the Query service of a node, by the port of its cluster management REST API.
var queryServicePorts = map[string]string{
	"":      "8093",
	"8091":  "8093",
	"18091": "18093",
}

// queryServiceURL returns query_url when it is set. Otherwise it returns url without its path, with the port of the
// Query service when url has a default port of the REST API (queryServicePorts).
func (d funcDeps) queryServiceURL() (*url.URL, error) {
	if d.queryURL != "" {
		return web.ParseURL(d.queryURL)
	}
	u, err := web.ParseURL(d.request.URL)
	if err != nil {
		return nil, err
	}
	if port, ok := queryServicePorts[u.Port()]; ok {
		u.Host = net.JoinHostPort(u.Hostname(), port)
	}
	u.Path = ""
	return u, nil
}
