// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"context"
	_ "embed"
	"errors"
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
	collectorapi.Register("gearman", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Address: "127.0.0.1:4730",
			Timeout: confopt.Duration(time.Second),
		},
		store:   store,
		metrics: newMetrics(store.Write().SnapshotMeter("")),
		newConn: newGearmanConn,
	}
}

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Timeout            confopt.Duration `yaml:"timeout"                       json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics metrics

	newConn func(Config) gearmanConn
	conn    gearmanConn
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
	if c.Address == "" {
		return errors.New("config: 'address' not set")
	}

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.poll(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	stats, err := c.poll(ctx)
	if err != nil {
		return err
	}
	c.writeMetrics(stats)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.conn != nil {
		c.conn.disconnect()
		c.conn = nil
	}
}
