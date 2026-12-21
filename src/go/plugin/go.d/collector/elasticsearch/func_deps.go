// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"context"
	"net/http"
	"net/url"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/elasticsearch/elasticsearchfunc"
)

func (c *Collector) newFuncRouter() funcapi.MethodHandler {
	cfg := c.Functions
	cfg.Timeout = c.Timeout
	deps := funcDeps{
		client:  c.httpClient,
		request: c.RequestConfig,
	}
	return elasticsearchfunc.NewRouter(deps, cfg)
}

// funcDeps sends the requests of the Functions with the HTTP client, credentials and headers of the job.
type funcDeps struct {
	client  *http.Client
	request web.RequestConfig
}

func (d funcDeps) GetJSON(ctx context.Context, path string, query url.Values, dest any) error {
	req, err := web.NewHTTPRequestWithPath(ctx, d.request, path)
	if err != nil {
		return err
	}
	req.URL.RawQuery = query.Encode()
	return web.DoHTTP(d.client).RequestJSON(req, dest)
}
