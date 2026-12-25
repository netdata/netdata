// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("scaleio", collectorapi.Creator{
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

	charts    chartGroups
	templates *chartengine.TemplateSet

	client *client.Client

	polls     int
	inventory *inventory
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		// These messages quote no option values, so jobs with secret references can show them.
		return dyncfg.NewPublicError("config validation: "+err.Error(), err)
	}

	if err := c.initCharts(); err != nil {
		return fmt.Errorf("init charts: %w", err)
	}

	cli, err := client.New(ctx, c.ClientConfig, c.RequestConfig)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.client = cli

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	if err := c.client.Login(ctx); err != nil {
		return err
	}
	_, err := c.poll(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error { return c.collect(ctx) }

func (c *Collector) Cleanup(ctx context.Context) {
	if c.client != nil {
		c.client.Close(ctx)
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }
