// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"context"
	_ "embed"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("logind", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			Priority: 59999, // copied from the python collector
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Timeout: confopt.Duration(time.Second),
		},
		store:   store,
		metrics: newCollectorMetrics(store),
		newLogindConn: func(cfg Config) (logindConnection, error) {
			return newLogindConnection(cfg.Timeout.Duration())
		},
	}
}

type Config struct {
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics collectorMetrics

	conn          logindConnection
	newLogindConn func(config Config) (logindConnection, error)
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) Init(context.Context) error {
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.collect(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	counts, err := c.collect(ctx)
	if err != nil {
		return err
	}
	c.metrics.observe(counts)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.conn != nil {
		c.conn.Close()
		c.conn = nil
	}
}
