// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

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
	collectorapi.Register("puppet", collectorapi.Creator{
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
					URL: "https://127.0.0.1:8140",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(time.Second),
				},
			},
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
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store      metrix.CollectorStore
	metrics    collectorMetrics
	httpClient *http.Client
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}

func (c *Collector) Init(ctx context.Context) error {
	if c.URL == "" {
		return errors.New("url not set")
	}

	client, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("create http client: %v", err)
	}
	c.httpClient = client

	c.Debugf("using URL %s", c.RedactedURL())
	c.Debugf("using timeout: %s", c.Timeout)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.queryJVMMetrics(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	jvm, err := c.queryJVMMetrics(ctx)
	if err != nil {
		return err
	}

	c.metrics.observe(jvm)
	return nil
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}
