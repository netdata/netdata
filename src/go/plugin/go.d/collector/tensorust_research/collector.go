// SPDX-License-Identifier: GPL-3.0-or-later

package tensorust_research

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var chartTemplateYAML string

func init() {
	collectorapi.Register("tensorust_research", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults:        collectorapi.Defaults{UpdateEvery: 900},
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config:  Config{UpdateEvery: 900},
		store:   store,
		metrics: newMetrics(store),
		baseURL: "https://tools.tensorust.com/research-feeds/",
		now:     time.Now,
	}
}

type Collector struct {
	collectorapi.Base
	Config     `yaml:",inline" json:""`
	store      metrix.CollectorStore
	metrics    metrics
	httpClient *http.Client
	baseURL    string
	now        func() time.Time
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("check configuration: %w", err)
	}
	client, err := web.NewHTTPClient(ctx, web.ClientConfig{
		Timeout:           confopt.Duration(25 * time.Second),
		NotFollowRedirect: true,
	})
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.httpClient = client
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.scrape(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	sample, err := c.scrape(ctx)
	if err != nil {
		return err
	}
	c.metrics.observe(c.Source, sample, c.now())
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
