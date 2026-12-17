// SPDX-License-Identifier: GPL-3.0-or-later

package chrony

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
	collectorapi.Register("chrony", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Address: "127.0.0.1:323",
			Timeout: confopt.Duration(time.Second),
		},
		store:   store,
		mx:      newMetrics(store),
		newConn: newChronyConn,
	}
}

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty" json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty" json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address" json:"address"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store metrix.CollectorStore
	mx    metrics

	conn    chronyConn
	newConn func(c Config) (chronyConn, error)

	exec           chronyBinary
	hasServerStats bool
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	var err error
	if c.exec, err = c.initChronycBinary(); err != nil {
		c.Warningf("chronyc binary init failed: %v (serverstats metrics collection is disabled)", err)
	}

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.collect(ctx)
	return err
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Collect(ctx context.Context) error {
	data, err := c.collect(ctx)
	if err != nil {
		if data.tracking == nil {
			return err
		}
		// Detection requires activity, but a failed activity poll still leaves valid tracking data.
		c.Limit("chrony:activity", 1, time.Hour).Warning(err)
	}

	c.mx.writeTracking(data.tracking, data.collectedAt)
	c.mx.writeActivity(data.activity)
	if c.hasServerStats {
		c.mx.writeServerStats(data.packets)
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.conn != nil {
		c.conn.close()
		c.conn = nil
	}
}
