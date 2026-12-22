// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"context"
	_ "embed"
	"fmt"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/rethinkdb/rethinkdbfunc"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("rethinkdb", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: rethinkdbfunc.Methods,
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
			Address: "127.0.0.1:28015",
			Timeout: confopt.Duration(time.Second),
			Functions: rethinkdbfunc.FunctionsConfig{
				RunningQueries: rethinkdbfunc.RunningQueriesConfig{
					Limit: rethinkdbfunc.DefaultRunningQueriesLimit,
				},
			},
		},
		store:   store,
		metrics: newMetrics(store),
		connect: connectRethinkDB,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics metrics

	connect func(Config) (dbConn, error)

	connMu sync.Mutex // Functions use the connection concurrently with collection
	conn   dbConn     // nil while the job is not connected

	funcRouter funcapi.MethodHandler
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	funcCfg := c.Functions
	funcCfg.Timeout = c.Timeout
	c.funcRouter = rethinkdbfunc.NewRouter(funcDeps{c}, funcCfg)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.queryServers(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.funcRouter != nil {
		c.funcRouter.Cleanup(ctx)
	}
	if err := c.closeConn(); err != nil {
		c.Warningf("cleanup: error on closing the connection to %s: %v", c.Address, err)
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
