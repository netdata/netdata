// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("zfspool", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	return &Collector{
		Config: Config{
			BinaryPath: "/usr/bin/zpool",
			Timeout:    confopt.Duration(2 * time.Second),
		},
		// Each successful poll reports every pool and vdev. One missing from it is gone: its series and descriptors
		// are retired at once, together with its charts. A reading that zpool does not have is retired too, but its
		// chart stays while the poll still reports the pool or vdev.
		store: metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(1), metrix.WithDescriptorGraceCycles(0)),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	zpool zpoolCLI

	store     metrix.CollectorStore
	charts    *charttpl.Spec          // charts.yaml: the charts of one pool and of one vdev
	metrics   map[string]*poolMetrics // instruments of the charted pools and their vdevs, by pool name
	templates *chartengine.TemplateSet
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	zpool, err := c.initZpool()
	if err != nil {
		return fmt.Errorf("zpool exec initialization: %w", err)
	}
	c.zpool = zpool

	charts, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode zfspool charts: %w", err)
	}
	c.charts = charts

	// No charts until the first poll reports a pool.
	return c.setPools(nil)
}

func (c *Collector) Check(ctx context.Context) error {
	return c.check(ctx)
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(context.Context) {}
