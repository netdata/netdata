// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"context"
	_ "embed"
	"errors"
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
		MethodHandler:   rethinkdbFunctionHandler,
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Address: "127.0.0.1:28015",
			Timeout: confopt.Duration(time.Second),
			Functions: FunctionsConfig{
				RunningQueries: RunningQueriesConfig{
					Limit: defaultRunningQueriesLimit,
				},
			},
		},
		store:   store,
		metrics: newMetrics(store),
		newConn: newRethinkdbConn,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store        metrix.CollectorStore
	metrics      metrics
	serverLabels map[string]metrix.LabelSet

	newConn func(Config) (rdbConn, error)

	// Functions can read the connection while the job starts or stops.
	rdbMu   sync.Mutex
	rdb     rdbConn
	handler funcapi.MethodHandler
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if c.Address == "" {
		return errors.New("config: address is not set")
	}
	c.handler = rethinkdbfunc.New(funcDeps{c}, rethinkdbfunc.Settings{
		Disabled: c.Functions.RunningQueries.Disabled,
		Timeout:  c.runningQueriesTimeout(),
		Limit:    c.runningQueriesLimit(),
	})
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return c.collectStats(ctx, false)
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Collect(ctx context.Context) error {
	return c.collectStats(ctx, true)
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.handler != nil {
		c.handler.Cleanup(ctx)
	}
	c.serverLabels = nil
	c.rdbMu.Lock()
	conn := c.rdb
	c.rdb = nil
	c.rdbMu.Unlock()
	if conn != nil {
		if err := conn.close(); err != nil {
			c.Warningf("cleanup: error on closing client [%s]: %v", c.Address, err)
		}
	}
}
