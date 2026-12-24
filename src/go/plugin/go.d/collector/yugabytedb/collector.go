// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/prometheus"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/yugabytedb/yugabytedbfunc"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("yugabytedb", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 5,
		},
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: yugabytedbfunc.Methods,
		MethodHandler: func(job collectorapi.RuntimeJob) funcapi.MethodHandler {
			c, ok := job.Collector().(*Collector)
			if !ok {
				return nil
			}
			return c.funcRouter
		},
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			HTTPConfig: web.HTTPConfig{
				RequestConfig: web.RequestConfig{
					URL: "http://127.0.0.1:7000/prometheus-metrics",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(time.Second),
				},
			},
			Functions: yugabytedbfunc.FunctionsConfig{
				TopQueries: yugabytedbfunc.QueryConfig{
					Limit: yugabytedbfunc.DefaultQueryLimit,
				},
				RunningQueries: yugabytedbfunc.QueryConfig{
					Limit: yugabytedbfunc.DefaultQueryLimit,
				},
			},
		},

		store:           store,
		metrics:         newCollectorMetrics(store),
		chartedServices: make(map[string]bool),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics *collectorMetrics

	charts          chartGroups
	templates       *chartengine.TemplateSet
	chartedServices map[string]bool

	prom prometheus.Prometheus

	serverType string // found by the first successful scrape

	funcRouter funcapi.MethodHandler
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("validate config: %w", err)
	}

	prom, err := c.initPrometheusClient(ctx)
	if err != nil {
		return fmt.Errorf("initialize Prometheus client: %w", err)
	}
	c.prom = prom

	if err := c.initCharts(); err != nil {
		return fmt.Errorf("initialize charts: %w", err)
	}

	funcCfg := c.Functions
	funcCfg.Timeout = c.Timeout
	c.funcRouter = yugabytedbfunc.NewRouter(funcDeps{c}, funcCfg)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.scrape(ctx)
	return err
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.prom != nil && c.prom.HTTPClient() != nil {
		c.prom.HTTPClient().CloseIdleConnections()
	}
	if c.funcRouter != nil {
		c.funcRouter.Cleanup(ctx)
	}
}
