// SPDX-License-Identifier: GPL-3.0-or-later

package squid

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
var chartTemplate string

func init() {
	collectorapi.Register("squid", collectorapi.Creator{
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
					URL: "http://127.0.0.1:3128",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(time.Second),
				},
			},
		},
		store:    store,
		counters: newCounters(store),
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
	counters   metrix.SnapshotMeasureSetGauge
	httpClient *http.Client
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplate
}

func (c *Collector) Init(ctx context.Context) error {
	if c.URL == "" {
		return errors.New("config: url not set")
	}

	clientConfig := c.ClientConfig
	if c.authenticatesToSquid() {
		// collectCounters sends them to Squid.
		clientConfig.ProxyUsername, clientConfig.ProxyPassword = "", ""
	}

	client, err := web.NewHTTPClient(ctx, clientConfig)
	if err != nil {
		return fmt.Errorf("init http client: %w", err)
	}
	c.httpClient = client

	c.Debugf("using URL %s", c.RedactedURL())
	c.Debugf("using timeout: %s", c.Timeout)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.collectCounters(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	values, err := c.collectCounters(ctx)
	if err != nil {
		return err
	}
	c.counters.ObserveFields(values)
	return nil
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}
