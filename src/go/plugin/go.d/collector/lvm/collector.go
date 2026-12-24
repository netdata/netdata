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
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	lvs lvsCLI

	store      metrix.CollectorStore
	poolCharts *charttpl.Spec                            // charts.yaml: the charts of one thin pool
	poolGauges map[poolID]metrix.SnapshotMeasureSetGauge // one per charted pool
	templates  *chartengine.TemplateSet
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Init(context.Context) error {
	c.lvs = c.initLVS()
	return c.initCharts()
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.pollPools(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	pools, err := c.pollPools(ctx)
	if err != nil {
		return err
	}
	// A pool missing from the report has no readings: its charts get gaps.
	for id, gauge := range c.poolGauges {
		writePoolUsage(gauge, pools[id])
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
