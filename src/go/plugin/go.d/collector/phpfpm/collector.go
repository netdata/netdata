// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("phpfpm", collectorapi.Creator{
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
					URL: "http://127.0.0.1/status?full&json",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(time.Second),
				},
			},
			FcgiPath: "/status",
		},
		store:   store,
		metrics: newCollectorMetrics(store),
	}
}

type Config struct {
	Vnode              string `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	web.HTTPConfig     `       yaml:",inline"                       json:""`
	Socket             string `yaml:"socket,omitempty"              json:"socket"`
	Address            string `yaml:"address,omitempty"             json:"address"`
	FcgiPath           string `yaml:"fcgi_path,omitempty"           json:"fcgi_path"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	client  client
	store   metrix.CollectorStore
	metrics collectorMetrics
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	cli, err := c.initClient(ctx)
	if err != nil {
		return fmt.Errorf("init client: %v", err)
	}
	c.client = cli

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.client.getStatus(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	st, err := c.client.getStatus(ctx)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.metrics.observe(st)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if cli, ok := c.client.(*httpClient); ok {
		cli.client.CloseIdleConnections()
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
