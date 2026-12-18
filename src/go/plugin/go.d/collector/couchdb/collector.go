// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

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

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("couchdb", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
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
					URL: "http://127.0.0.1:5984",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(2 * time.Second),
				},
			},
			Node: "_local",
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
	Node               string `yaml:"node,omitempty"                json:"node"`
	Databases          string `yaml:"databases,omitempty"           json:"databases"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics metrics

	httpClient    *http.Client
	databases     []string
	dbRequestBody string
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(ctx); err != nil {
		return fmt.Errorf("check configuration: %w", err)
	}
	if err := c.initDatabases(); err != nil {
		return fmt.Errorf("configure databases: %w", err)
	}

	client, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return fmt.Errorf("init HTTP client: %w", err)
	}
	c.httpClient = client
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	if err := c.pingCouchDB(ctx); err != nil {
		return err
	}
	// The welcome page alone does not establish access to any metrics endpoint.
	_, err := c.scrapeCouchDB(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	snapshot, err := c.scrapeCouchDB(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(snapshot, c.databases)
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Cleanup(context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}
