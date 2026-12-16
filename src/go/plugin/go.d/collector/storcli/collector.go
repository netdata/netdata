// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("storcli", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Timeout: confopt.Duration(time.Second * 2),
		},
		store:       store,
		metrics:     newMetrics(store),
		controllers: make(map[int]*controllerCharts),
		drives:      make(map[driveID]*driveCharts),
	}
}

type Config struct {
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration `yaml:"timeout,omitempty"      json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	exec    storCli
	store   metrix.CollectorStore
	metrics collectorMetrics

	controllers map[int]*controllerCharts
	drives      map[driveID]*driveCharts
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	storExec, err := c.initStorCliExec()
	if err != nil {
		return fmt.Errorf("storcli exec initialization: %w", err)
	}
	c.exec = storExec

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.poll(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	sample, err := c.poll(ctx)
	if err != nil {
		return err
	}
	c.writeMetrics(sample)
	return ctx.Err()
}

func (c *Collector) Cleanup(context.Context) {}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
