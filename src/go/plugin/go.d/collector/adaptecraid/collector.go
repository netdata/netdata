// SPDX-License-Identifier: GPL-3.0-or-later

package adaptecraid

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
	collectorapi.Register("adaptec_raid", collectorapi.Creator{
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
		store:    store,
		metrics:  newDeviceMetrics(store),
		logical:  make(map[string]metrix.LabelSet),
		physical: make(map[string]physicalDeviceCharts),
	}
}

type Config struct {
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration `yaml:"timeout,omitempty"      json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	exec    arcconfCli
	store   metrix.CollectorStore
	metrics deviceMetrics

	logical  map[string]metrix.LabelSet
	physical map[string]physicalDeviceCharts
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	arcconf, err := c.initArcconfCliExec()
	if err != nil {
		return fmt.Errorf("arcconf exec initialization: %w", err)
	}
	c.exec = arcconf

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.collectDevices(ctx)
	return err
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}

func (c *Collector) Collect(ctx context.Context) error {
	devices, err := c.collectDevices(ctx)
	if err != nil {
		return err
	}
	c.writeMetrics(devices)
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
