// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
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
	collectorapi.Register("pihole", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 1,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			HTTPConfig: web.HTTPConfig{
				RequestConfig: web.RequestConfig{
					URL:      "http://127.0.0.1",
					Password: "",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(time.Second * 1),
				},
			},
		},
		store:   store,
		metrics: newMetrics(store),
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

	store   metrix.CollectorStore
	metrics metrics

	httpClient *http.Client
	auth       *ftlAPIAuthResponse
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if c.URL == "" {
		return errors.New("url not set")
	}
	if c.Password == "" {
		return errors.New("password not set")
	}

	httpClient, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("init http client: %v", err)
	}
	c.httpClient = httpClient

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.fetchSummary(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	summary, err := c.fetchSummary(ctx)
	if err != nil {
		return err
	}
	c.metrics.observe(summary)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
