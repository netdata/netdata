// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package intelgpu

import (
	"context"
	_ "embed"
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
		mx:      newGPUMetrics(store),
		engines: make(map[string]metrix.SnapshotMeasureSetGauge),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store metrix.CollectorStore
	mx    gpuMetrics

	top     gpuTop
	engines map[string]metrix.SnapshotMeasureSetGauge // by the name intel_gpu_top reports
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
	top, err := newGPUTopProcess(c.Config, c.Logger)
	if err != nil {
		return fmt.Errorf("init intel_gpu_top: %w", err)
	}
	c.top = top

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return c.check(ctx)
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(context.Context) {
	if c.top != nil {
		c.top.stop()
	}
}
