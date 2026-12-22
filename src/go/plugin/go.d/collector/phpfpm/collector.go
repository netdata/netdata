// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("phpfpm", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config:  defaultConfig(),
		store:   store,
		metrics: newCollectorMetrics(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics collectorMetrics

	client statusClient
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(ctx); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	client, err := newStatusClient(ctx, c.Config)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.client = client

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.client.fetchStatus(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	status, err := c.client.fetchStatus(ctx)
	if err != nil {
		return err
	}
	c.metrics.observe(status)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.client != nil {
		c.client.closeIdleConnections()
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
