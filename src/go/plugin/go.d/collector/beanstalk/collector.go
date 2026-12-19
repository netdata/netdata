// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var chartTemplateYAML string

func init() {
	collectorapi.Register("beanstalk", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Address:      "127.0.0.1:11300",
			Timeout:      confopt.Duration(time.Second),
			TubeSelector: "*",
		},
		store:   store,
		metrics: newMetrics(store),
		newConn: newBeanstalkConn,
		now:     time.Now,
		tubes:   make(map[string]*tube),
	}
}

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	TubeSelector       string           `yaml:"tube_selector,omitempty"       json:"tube_selector"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics metrics

	newConn func(Config, *logger.Logger) beanstalkConn
	conn    beanstalkConn

	now             func() time.Time
	lastDiscovery   time.Time
	discoveredTubes []string
	tubeMatcher     matcher.Matcher
	tubes           map[string]*tube
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	selector, err := c.initTubeSelector()
	if err != nil {
		return fmt.Errorf("failed to init tube selector: %w", err)
	}
	c.tubeMatcher = selector
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	// Detection requires all selected queries to succeed. Keep the tube identities, never the readings.
	_, tubes, err := c.poll(ctx)
	if err != nil {
		return err
	}
	for _, stats := range tubes {
		c.trackTube(stats.Name)
	}
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	stats, tubes, err := c.poll(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if stats == nil {
		return err
	}
	if err != nil {
		c.Limit("beanstalk:tubes", 1, time.Hour).Warningf("incomplete tube statistics: %v", err)
	}

	c.metrics.writeServer(stats)
	c.writeTubes(tubes, err == nil)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.conn != nil {
		if err := c.conn.disconnect(); err != nil {
			c.Warningf("error on disconnect: %s", err)
		}
		c.conn = nil
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
