// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mongodb/mongofunc"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("mongodb", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: mongofunc.Methods,
		MethodHandler:   mongoFunctionHandler,
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			URI:     "mongodb://localhost:27017",
			Timeout: confopt.Duration(time.Second),
			Functions: mongofunc.FunctionsConfig{
				TopQueries: mongofunc.TopQueriesConfig{
					Timeout: confopt.Duration(10 * time.Second),
					Limit:   mongofunc.DefaultTopQueriesLimit,
				},
			},
		},

		conn:    &mongoClient{},
		store:   store,
		metrics: newCollectorMetrics(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	conn       mongoConn
	dbSelector matcher.Matcher // nil without a databases selector
	funcRouter funcapi.MethodHandler

	store   metrix.CollectorStore
	metrics collectorMetrics
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %v", err)
	}

	if err := c.initDatabaseSelector(); err != nil {
		return fmt.Errorf("init database selector: %v", err)
	}

	c.funcRouter = mongofunc.NewRouter(funcDeps{c}, mongofunc.Config{
		Functions: c.Functions,
		Timeout:   c.Timeout.Duration(),
	})

	return nil
}

// Check runs every command a collection needs, because a connection alone does not prove the permissions for them.
func (c *Collector) Check(ctx context.Context) error {
	return metrix.CheckSnapshot(ctx, c.store, c.readSnapshot, c.observeSnapshot)
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

// Collect publishes whatever was read before a command failed. It fails when the server status is missing or ctx is done.
func (c *Collector) Collect(ctx context.Context) error {
	s, err := c.readSnapshot(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		if s.status == nil {
			return err
		}
		c.Limit("mongodb:partial", 1, time.Hour).Warningf("partial collection: %v", err)
	}

	c.metrics.writeCommonValues(s.status)
	c.metrics.writeDocumentValues(&s.status.Metrics)
	if err := c.observeSnapshot(s); err != nil {
		return err
	}

	return ctx.Err()
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.funcRouter != nil {
		c.funcRouter.Cleanup(ctx)
	}
	if c.conn == nil {
		return
	}
	if err := c.conn.close(ctx); err != nil {
		c.Warningf("cleanup: error on closing mongo conn: %v", err)
	}
}
