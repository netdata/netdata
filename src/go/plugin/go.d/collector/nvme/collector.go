// SPDX-License-Identifier: GPL-3.0-or-later

package nvme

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
	collectorapi.Register("nvme", collectorapi.Creator{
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
		store:   store,
		metrics: newControllerMetrics(store),
	}
}

type Config struct {
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics controllerMetrics
	cli     nvmeCLI

	// controllers maps each controller device path to the labels of its charts.
	controllers map[string]metrix.LabelSet
	nextList    time.Time
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	cli, err := c.initNVMeCLI()
	if err != nil {
		return fmt.Errorf("init nvme-cli exec: %w", err)
	}
	c.cli = cli

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return c.poll(ctx, true)
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.poll(ctx, false)
}

func (c *Collector) Cleanup(context.Context) {}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
