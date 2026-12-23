// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("scaleio", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			HTTPConfig: web.HTTPConfig{
				RequestConfig: web.RequestConfig{
					URL: "https://127.0.0.1",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(time.Second),
				},
			},
		},
		store:  store,
		system: store.Write().SnapshotMeter("").MeasureSetGauge("system", metrix.WithMeasureSetFields(systemFields...)),
		pools:  make(map[string]poolMetrics),
		sdcs:   make(map[string]metrix.SnapshotMeasureSetGauge),
	}
}

type Config struct {
	Vnode              string `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	web.HTTPConfig     `       yaml:",inline"                       json:""`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	client *client.Client
	store  metrix.CollectorStore
	system metrix.SnapshotMeasureSetGauge
	pools  map[string]poolMetrics
	sdcs   map[string]metrix.SnapshotMeasureSetGauge

	templates             *chartengine.TemplateSet
	poolCharts, sdcCharts charttpl.Group

	discovered *instances
	runs       int
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if c.Username == "" || c.Password == "" {
		return errors.New("config: username and password aren't set")
	}

	if err := c.initCharts(); err != nil {
		return err
	}

	cli, err := client.New(ctx, c.ClientConfig, c.RequestConfig)
	if err != nil {
		return fmt.Errorf("error on creating ScaleIO client: %v", err)
	}
	c.client = cli

	c.Debugf("using URL %s", c.RedactedURL())
	c.Debugf("using timeout: %s", c.Timeout)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	if err := c.client.Login(ctx); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	// Probe both API operations and keep the discovered inventory for the first poll.
	_, err := c.fetchStatistics(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	stats, err := c.fetchStatistics(ctx)
	if err != nil {
		return err
	}

	c.system.ObserveFields(systemValues(stats.System))
	c.collectStoragePools(stats.StoragePool)
	c.collectSDCs(stats.Sdc)
	return ctx.Err()
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.client == nil {
		return
	}
	_ = c.client.Logout(ctx)
}
