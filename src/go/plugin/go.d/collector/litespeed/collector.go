// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package litespeed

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
	collectorapi.Register("litespeed", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10, // The .rtreport files are generated per worker, and updated every 10 seconds.
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			ReportsDir: "/opt/litespeed",
		},
		checkDir: true,
		store:    store,
		report:   newReportGauge(store),
	}
}

type Config struct {
	UpdateEvery int    `yaml:"update_every,omitempty" json:"update_every"`
	ReportsDir  string `yaml:"reports_dir" json:"reports_dir"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	checkDir bool

	store  metrix.CollectorStore
	report metrix.SnapshotMeasureSetGauge
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if c.ReportsDir == "" {
		return errors.New("reports_dir is required")
	}
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.collect(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	totals, err := c.collect(ctx)
	if err != nil {
		return err
	}
	c.report.ObservePoint(metrix.MeasureSetPoint{Values: totals[:]})
	return nil
}

func (c *Collector) Cleanup(context.Context) {}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
