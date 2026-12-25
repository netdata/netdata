// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"context"
	_ "embed"
	"fmt"
	"net"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("unbound", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config:         defaultConfig(),
		store:          store,
		metrics:        newServerMetrics(store),
		interfaceAddrs: net.InterfaceAddrs,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store     metrix.CollectorStore
	metrics   *serverMetrics
	charts    *charttpl.Spec
	templates *chartengine.TemplateSet

	client *controlClient

	interfaceAddrs func() ([]net.Addr, error)

	prevCacheMisses float64
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	// First: the file can change the connection settings and the statistics mode.
	if err := c.useUnboundConf(); err != nil {
		return err
	}

	client, err := newControlClient(ctx, c.Config)
	if err != nil {
		return fmt.Errorf("create the Unbound client: %w", err)
	}
	c.client = client

	if err := c.initCharts(); err != nil {
		return fmt.Errorf("init charts: %w", err)
	}

	c.Debugf("address: %s, use_tls: %v, cumulative_stats: %v", c.Address, c.UseTLS, c.Cumulative)

	return nil
}

func (c *Collector) Check(ctx context.Context) error { return c.check(ctx) }

func (c *Collector) Collect(ctx context.Context) error { return c.collect(ctx) }

func (c *Collector) Cleanup(context.Context) {}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }
