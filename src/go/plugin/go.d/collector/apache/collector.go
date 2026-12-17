// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"context"
	_ "embed"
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

func init() {
	collectorapi.Register("apache", collectorapi.Creator{
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		JobConfigSchema: configSchema,
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			HTTPConfig: web.HTTPConfig{
				RequestConfig: web.RequestConfig{
					URL: "http://127.0.0.1/server-status?auto",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(time.Second),
				},
			},
		},
		store:   store,
		metrics: newStatusMetrics(store),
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

	httpClient *http.Client
	store      metrix.CollectorStore
	metrics    statusMetrics
	charts     *chartSelection
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %v", err)
	}

	httpClient, err := c.initHTTPClient(ctx)
	if err != nil {
		return fmt.Errorf("init HTTP client: %v", err)
	}
	c.httpClient = httpClient

	c.Debugf("using URL %s", c.RedactedURL())
	c.Debugf("using timeout: %s", c.Timeout)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.scrapeStatus(ctx)
	return err
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Collect(ctx context.Context) error {
	status, err := c.scrapeStatus(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(status, c.charts)
	return nil
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}
