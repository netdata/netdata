// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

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
	collectorapi.Register("hdfs", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	config := Config{
		HTTPConfig: web.HTTPConfig{
			RequestConfig: web.RequestConfig{
				URL: "http://127.0.0.1:9870/jmx",
			},
			ClientConfig: web.ClientConfig{
				Timeout: confopt.Duration(time.Second),
			},
		},
	}

	store := metrix.NewCollectorStore()
	return &Collector{
		Config:  config,
		store:   store,
		metrics: newMetrics(store),
	}
}

type Config struct {
	Vnode              string `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int    `yaml:"update_every"                  json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	web.HTTPConfig     `       yaml:",inline"                       json:""`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics metrics

	httpClient *http.Client
	nodeType   string
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if c.URL == "" {
		return errors.New("URL is required but not set")
	}

	httpClient, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("failed to create HTTP client: %w", err)
	}
	c.httpClient = httpClient

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	beans, err := c.fetchJMX(ctx)
	if err != nil {
		return err
	}
	if beans.processName != nameNodeType && beans.processName != dataNodeType {
		return errors.New("expected a NameNode or DataNode in JvmMetrics")
	}
	if _, err := c.decodeMetrics(beans, beans.processName); err != nil {
		return err
	}
	c.nodeType = beans.processName
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	if c.nodeType == "" {
		return errors.New("HDFS node type has not been detected")
	}
	beans, err := c.fetchJMX(ctx)
	if err != nil {
		return err
	}
	sample, err := c.decodeMetrics(beans, c.nodeType)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.metrics.write(sample)
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Cleanup(ctx context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}
