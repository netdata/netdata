// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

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

func init() {
	collectorapi.Register("hddtemp", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Address: "127.0.0.1:7634",
			Timeout: confopt.Duration(time.Second),
		},
		store:   store,
		metrics: newDiskMetrics(store),
		disks:   make(map[string]*diskCharts),
	}
}

type Config struct {
	UpdateEvery        int              `yaml:"update_every" json:"update_every"`
	Address            string           `yaml:"address" json:"address"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Timeout            confopt.Duration `yaml:"timeout" json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	conn hddtempConn

	store   metrix.CollectorStore
	metrics diskMetrics
	disks   map[string]*diskCharts
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if c.Address == "" {
		return fmt.Errorf("config: 'address' not set")
	}

	c.conn = newHddTempConn(c.Config)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.readDisks(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	readings, err := c.readDisks(ctx)
	if err != nil {
		return err
	}
	c.writeMetrics(readings)
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}

func (c *Collector) Cleanup(context.Context) {}
