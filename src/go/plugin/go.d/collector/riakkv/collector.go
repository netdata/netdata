// SPDX-License-Identifier: GPL-3.0-or-later

package riakkv

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("riakkv", collectorapi.Creator{
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		// Riak refreshes /stats once a second. Poll every two seconds to avoid jitter.
		Defaults: collectorapi.Defaults{
			UpdateEvery: 2,
		},
		JobConfigSchema: configSchema,
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	return &Collector{
		Config: defaultConfig(),
		store:  metrix.NewCollectorStore(),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics collectorMetrics

	httpClient *http.Client
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if c.URL == "" {
		return errors.New("config: url not set")
	}

	httpClient, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.httpClient = httpClient

	c.Debugf("using URL %s", c.RedactedURL())
	c.Debugf("using timeout: %s", c.Timeout)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.getStats(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	stats, err := c.getStats(ctx)
	if err != nil {
		return err
	}
	c.metrics.observe(stats)
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}
