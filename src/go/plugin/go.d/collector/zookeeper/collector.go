// SPDX-License-Identifier: GPL-3.0-or-later

package zookeeper

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("zookeeper", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Address: "127.0.0.1:2181",
			Timeout: confopt.Duration(time.Second),
			UseTLS:  false,
		},
		store:   store,
		metrics: newMetrics(store),
	}
}

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	tlscfg.TLSConfig   `yaml:",inline" json:""`
	UseTLS             bool `yaml:"use_tls,omitempty"             json:"use_tls"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics zkMetrics
	fetcher
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if err := c.verifyConfig(); err != nil {
		return fmt.Errorf("invalid config: %v", err)
	}

	f, err := c.initZookeeperFetcher(ctx)
	if err != nil {
		return fmt.Errorf("init zookeeper fetcher: %v", err)
	}
	c.fetcher = f

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.readMntr(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	stats, err := c.readMntr(ctx)
	if err != nil {
		return err
	}
	c.metrics.observe(stats)
	return nil
}

func (c *Collector) Cleanup(context.Context) {}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
