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
var chartsYAML string

// CockroachDB samples runtime metrics every ten seconds.
// https://github.com/cockroachdb/cockroach/blob/d5ffbf76fb4c4ef802836529188e4628476879bd/pkg/server/config.go#L56-L58
const dbSamplingInterval = 10

const defaultQueryLimit = 500

func init() {
	collectorapi.Register("cockroachdb", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: dbSamplingInterval,
		},
		SharedFunctions: crdbfunc.Methods,
		MethodHandler:   cockroachFunctionHandler,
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
					URL: "http://127.0.0.1:8080/_status/vars",
				},
				ClientConfig: web.ClientConfig{
					Timeout: confopt.Duration(time.Second),
				},
			},
			Functions: FunctionsConfig{
				TopQueries: TopQueriesConfig{
					Limit: defaultQueryLimit,
				},
				RunningQueries: RunningQueriesConfig{
					Limit: defaultQueryLimit,
				},
			},
		},
		store:   store,
		metrics: newCollectorMetrics(store),
	}
}

type Config struct {
	Vnode              string          `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int             `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int             `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Functions          FunctionsConfig `yaml:"functions,omitempty"           json:"functions"`
	web.HTTPConfig     `                yaml:",inline"                       json:""`
}

type FunctionsConfig struct {
	DSN            string               `yaml:"dsn,omitempty"             json:"dsn,omitempty"`
	TopQueries     TopQueriesConfig     `yaml:"top_queries,omitempty"     json:"top_queries"`
	RunningQueries RunningQueriesConfig `yaml:"running_queries,omitempty" json:"running_queries"`
}

type TopQueriesConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

type RunningQueriesConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

func queryConfig(disabled bool, limit int, timeout, fallback confopt.Duration) crdbfunc.QueryConfig {
	if timeout == 0 {
		timeout = fallback
	}
	if limit <= 0 {
		limit = defaultQueryLimit
	}
	return crdbfunc.QueryConfig{
		Disabled: disabled,
		Limit:    limit,
		Timeout:  timeout.Duration(),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics *collectorMetrics

	prom prometheus.Prometheus

	funcRouter *crdbfunc.Router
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

	top, running := c.Functions.TopQueries, c.Functions.RunningQueries
	c.funcRouter = crdbfunc.NewRouter(functionDeps{c}, crdbfunc.Config{
		TopQueries:     queryConfig(top.Disabled, top.Limit, top.Timeout, c.Timeout),
		RunningQueries: queryConfig(running.Disabled, running.Limit, running.Timeout, c.Timeout),
	})

	if c.UpdateEvery < dbSamplingInterval {
		c.Warningf("'update_every'(%d) is lower than CockroachDB default sampling interval (%d)",
			c.UpdateEvery, dbSamplingInterval)
	}

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.scrape(ctx)
	return err
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartsYAML }

func (c *Collector) Collect(ctx context.Context) error {
	series, err := c.scrape(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(series)
	return ctx.Err()
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.prom != nil && c.prom.HTTPClient() != nil {
		c.prom.HTTPClient().CloseIdleConnections()
	}
	if c.funcRouter != nil {
		c.funcRouter.Cleanup(ctx)
	}
}

func cockroachFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}
