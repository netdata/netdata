// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

func clickhouseFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}

type funcDeps struct {
	client  *http.Client
	request web.RequestConfig
}

func (d funcDeps) QueryJSON(ctx context.Context, query string, dest any) error {
	req, err := newQueryRequest(ctx, d.request, query)
	if err != nil {
		return err
	}
	return web.DoHTTP(d.client).RequestJSON(req, dest)
}
