// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("pihole", collectorapi.Creator{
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

	client *apiClient
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		// These messages quote no option values, so jobs with secret references can show them.
		return dyncfg.NewPublicError("config validation: "+err.Error(), err)
	}

	client, err := newAPIClient(ctx, c.HTTPConfig)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.client = client

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.client.fetchSummary(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	summary, err := c.client.fetchSummary(ctx)
	if err != nil {
		return err
	}
	c.metrics.observe(summary)
	return nil
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.client == nil {
		return
	}
	if err := c.client.close(ctx); err != nil {
		c.Warning(err)
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
