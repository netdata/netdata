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

//go:embed charts.yaml
var chartTemplateYAML string

func init() {
	collectorapi.Register("isc_dhcpd", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			LeasesPath: "/var/lib/dhcp/dhcpd.leases", // Debian and Ubuntu packages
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
	activeLeases int64 // in all pools and outside them

	countedFile os.FileInfo // the lease file that the counts come from, nil before the first count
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

	pools, err := newPools(c.Pools, c.metrics)
	if err != nil {
		return fmt.Errorf("config validation: %w", err)
	}
	c.pools = pools

	c.Debugf("monitoring %d address pools with the leases of '%s'", len(c.pools), c.LeasesPath)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return c.refreshCounts(ctx)
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(context.Context) {}
