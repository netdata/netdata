// SPDX-License-Identifier: GPL-3.0-or-later

package intelgpu

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("intelgpu", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		store:   store,
		metrics: newGPUMetrics(store),
	}
}

type Config struct {
	UpdateEvery int    `yaml:"update_every,omitempty" json:"update_every"`
	Device      string `yaml:"device,omitempty"       json:"device"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	exec    intelGpuTop
	store   metrix.CollectorStore
	metrics gpuMetrics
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
	if c.exec == nil {
		topExec, err := c.initIntelGPUTopExec()
		if err != nil {
			return fmt.Errorf("init intelgpu top exec: %w", err)
		}
		c.exec = topExec
	}

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	if c.exec == nil {
		return errors.New("collector not initialized")
	}
	if err := c.exec.start(ctx); err != nil {
		return err
	}
	_, err := c.readSample(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	if c.exec == nil {
		return errors.New("collector not initialized")
	}
	stats, err := c.readSample(ctx)
	if err != nil {
		return err
	}
	c.metrics.observe(stats)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.exec != nil {
		c.exec.stop()
		c.exec = nil
	}
}
