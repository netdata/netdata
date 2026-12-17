// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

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
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/cockroachdb/crdbfunc"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

// metricsSampleInterval is how often, in seconds, CockroachDB refreshes its runtime metrics by default.
// https://github.com/cockroachdb/cockroach/blob/d5ffbf76fb4c4ef802836529188e4628476879bd/pkg/server/config.go#L56-L58
const metricsSampleInterval = 10

func init() {
	collectorapi.Register("cockroachdb", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: metricsSampleInterval,
		},
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: crdbfunc.Methods,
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
					URL: "http://127.0.0.1:8080/_status/vars",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(time.Second),
				},
			},
			Functions: crdbfunc.FunctionsConfig{
				TopQueries: crdbfunc.QueryConfig{
					Limit: crdbfunc.DefaultQueryLimit,
				},
				RunningQueries: crdbfunc.QueryConfig{
					Limit: crdbfunc.DefaultQueryLimit,
				},
			},
		},

		store:   store,
		metrics: newCollectorMetrics(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics *collectorMetrics

	prom prometheus.Prometheus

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

	funcCfg := c.Functions
	funcCfg.Timeout = c.Timeout
	c.funcRouter = crdbfunc.NewRouter(funcDeps{c}, funcCfg)

	if c.UpdateEvery < metricsSampleInterval {
		c.Warningf("'update_every' (%d) is lower than the default CockroachDB sampling interval (%d)",
			c.UpdateEvery, metricsSampleInterval)
	}

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.scrape(ctx)
	return err
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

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
