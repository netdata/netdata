// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import (
	"context"
	_ "embed"
	"fmt"
	"os"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

func init() {
	collectorapi.Register("isc_dhcpd", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 1,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			LeasesPath: "/var/lib/dhcp/dhcpd.leases",
		},
		store:   store,
		metrics: newCollectorMetrics(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics collectorMetrics

	pools        []ipPool
	leasesFile   os.FileInfo
	activeLeases int
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	pools, err := c.initPools()
	if err != nil {
		return fmt.Errorf("ip pools init: %w", err)
	}
	c.pools = pools
	c.leasesFile = nil

	c.Debugf("monitoring leases file: %v", c.LeasesPath)
	c.Debugf("monitoring %d ip pools", len(c.pools))
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return c.refreshLeases(ctx)
}

func (c *Collector) Collect(ctx context.Context) error {
	if err := c.refreshLeases(ctx); err != nil {
		return err
	}
	c.writeMetrics()
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
