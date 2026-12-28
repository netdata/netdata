// SPDX-License-Identifier: GPL-3.0-or-later

package vcsa

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/vcsa/client"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("vcsa", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: defaultUpdateEvery,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: defaultConfig(),
		store:  store,
		checks: newHealthChecks(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store  metrix.CollectorStore
	checks []healthCheck

	client *client.Client
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		// These messages quote no option values, so jobs with secret references can show them.
		return dyncfg.NewPublicError("config validation: "+err.Error(), err)
	}

	cli, err := client.New(ctx, c.ClientConfig, c.RequestConfig)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.client = cli

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.readHealth(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error { return c.collect(ctx) }

func (c *Collector) Cleanup(ctx context.Context) {
	if c.client == nil {
		return
	}
	if err := c.client.Close(ctx); err != nil {
		c.Warning(err)
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
