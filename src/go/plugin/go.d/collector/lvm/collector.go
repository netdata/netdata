// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"context"
	_ "embed"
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
	collectorapi.Register("lvm", collectorapi.Creator{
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
			Timeout: confopt.Duration(2 * time.Second),
		},
		store: metrix.NewCollectorStore(),
		pools: make(map[poolID]metrix.SnapshotMeasureSetGauge),
	}
}

type Config struct {
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration `yaml:"timeout,omitempty"      json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	exec       lvmCLI
	store      metrix.CollectorStore
	pools      map[poolID]metrix.SnapshotMeasureSetGauge
	poolCharts *charttpl.Spec
	templates  *chartengine.TemplateSet
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Init(context.Context) error {
	c.exec = newLVMCLIExec(c.Timeout.Duration(), c.Logger)
	return c.initCharts()
}

func (c *Collector) Check(ctx context.Context) error {
	pools, err := c.queryThinPools(ctx)
	if err != nil {
		return err
	}
	// Keep the identities discovered by the probe, never its readings.
	return c.addPools(pools)
}

func (c *Collector) Collect(ctx context.Context) error {
	pools, err := c.queryThinPools(ctx)
	if err != nil {
		return err
	}
	if err := c.addPools(pools); err != nil {
		return err
	}
	c.writeUsage(pools)
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
