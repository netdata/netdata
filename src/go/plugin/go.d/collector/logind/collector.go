// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"context"
	_ "embed"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("logind", collectorapi.Creator{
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
		connect: connectToLogind,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics metrics

	connect func(ctx context.Context, timeout time.Duration) (logindConn, error)
	conn    logindConn
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error { return nil }

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.queryLogind(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	counts, err := c.queryLogind(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(counts)
	return nil
}

func (c *Collector) Cleanup(context.Context) { c.closeConnection() }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
