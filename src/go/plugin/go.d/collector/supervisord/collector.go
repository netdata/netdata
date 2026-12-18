// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("supervisord", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	// Each successful response is the full inventory. Retire missing series
	// and their descriptors with the corresponding process groups.
	store := metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(1), metrix.WithDescriptorGraceCycles(0))
	meter := store.Write().SnapshotMeter("")
	return &Collector{
		Config: Config{
			URL: "http://127.0.0.1:9001/RPC2",
			ClientConfig: web.ClientConfig{
				Timeout: confopt.Duration(time.Second),
			},
		},
		store:   store,
		meter:   meter,
		summary: newCountsGauge(meter, "summary"),
	}
}

type Config struct {
	Vnode              string `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	URL                string `yaml:"url"                           json:"url"`
	web.ClientConfig   `       yaml:",inline"                       json:""`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	client    supervisorClient
	store     metrix.CollectorStore
	meter     metrix.SnapshotMeter
	summary   metrix.SnapshotMeasureSetGauge
	groups    map[string]groupMetrics
	templates *chartengine.TemplateSet
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if err := c.verifyConfig(); err != nil {
		return fmt.Errorf("verify config: %w", err)
	}

	if err := c.setGroups(nil); err != nil {
		return err
	}

	client, err := c.initSupervisorClient(ctx)
	if err != nil {
		return fmt.Errorf("init supervisord client: %w", err)
	}
	c.client = client

	return nil
}

func (c *Collector) Check(context.Context) error {
	_, err := c.client.getAllProcessInfo()
	return err
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Collect(context.Context) error {
	info, err := c.client.getAllProcessInfo()
	if err != nil {
		return err
	}
	return c.collectProcesses(info)
}

func (c *Collector) Cleanup(context.Context) {
	if c.client != nil {
		c.client.closeIdleConnections()
	}
}
