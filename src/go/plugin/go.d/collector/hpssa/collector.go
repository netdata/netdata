// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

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
	collectorapi.Register("hpssa", collectorapi.Creator{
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
			Timeout: confopt.Duration(2 * time.Second),
		},
		store:   store,
		metrics: newMetrics(store),
	}
}

type Config struct {
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration `yaml:"timeout,omitempty"      json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store       metrix.CollectorStore
	metrics     metrics
	exec        ssacliBinary
	controllers map[string]*hpssaController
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
	ssacli, err := c.initSsacliBinary()
	if err != nil {
		return fmt.Errorf("ssacli exec initialization: %w", err)
	}
	c.exec = ssacli
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return c.poll(ctx)
}

func (c *Collector) Collect(ctx context.Context) error {
	if err := c.poll(ctx); err != nil {
		return err
	}
	c.metrics.write(c.controllers)
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
