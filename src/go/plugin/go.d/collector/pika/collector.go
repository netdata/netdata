// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("pika", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Address: "redis://@localhost:9221",
			Timeout: confopt.Duration(time.Second),
		},
		store:   store,
		metrics: newCollectorMetrics(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics *collectorMetrics

	pdb        redisClient
	identified bool
}

type redisClient interface {
	Info(ctx context.Context, section ...string) *redis.StringCmd
	Close() error
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	pdb, err := c.initRedisClient(ctx)
	if err != nil {
		return fmt.Errorf("init redis client: %w", err)
	}
	c.pdb = pdb
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return c.collectInfo(ctx, nil)
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Collect(ctx context.Context) error {
	return c.collectInfo(ctx, c.metrics)
}

func (c *Collector) Cleanup(context.Context) {
	if c.pdb == nil {
		return
	}
	if err := c.pdb.Close(); err != nil {
		c.Warningf("cleanup: error closing redis client: %v", err)
	}
	c.pdb = nil
	c.identified = false
}
