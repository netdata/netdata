// SPDX-License-Identifier: GPL-3.0-or-later

package consul

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/netdata/netdata/go/plugins/pkg/prometheus"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) validateConfig() error {
	if c.URL == "" {
		return errors.New("'url' not set")
	}
	return nil
}

func (c *Collector) initHTTPClient(ctx context.Context) (*http.Client, error) {
	return web.NewHTTPClient(ctx, c.ClientConfig)
}

const urlPathAgentMetrics = "/v1/agent/metrics"

func (c *Collector) initPrometheusClient(httpClient *http.Client) (prometheus.Prometheus, error) {
	u, err := web.ParseURL(c.URL)
	if err != nil {
		return nil, err
	}
	u.Path = urlPathAgentMetrics
	u.RawQuery = url.Values{
		"format": []string{"prometheus"},
	}.Encode()

	req := c.RequestConfig.Copy()
	req.URL = u.String()

	if c.ACLToken != "" {
		if req.Headers == nil {
			req.Headers = make(map[string]string)
		}
		req.Headers["X-Consul-Token"] = c.ACLToken
	}

	return prometheus.New(httpClient, req), nil
}
