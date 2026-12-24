// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import (
	"context"
	_ "embed"
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("uwsgi", collectorapi.Creator{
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
		metrics: newMetrics(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics metrics
	conn    uwsgiConn
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if c.Address == "" {
		return errors.New("config: 'address' not set")
	}

	c.conn = newUwsgiConn(c.Config)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.fetchWorkers(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	workers, err := c.fetchWorkers(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(workers)
	return ctx.Err()
}

func (c *Collector) Cleanup(context.Context) {}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
