// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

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
var chartTemplate string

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
			Databases: matcher.SimpleExpr{
				Includes: []string{},
				Excludes: []string{},
			},
			Functions: FunctionsConfig{
				TopQueries: TopQueriesConfig{
					Timeout: confopt.Duration(10 * time.Second),
					Limit:   500,
				},
			},
		},

		conn:    &mongoClient{},
		store:   store,
		metrics: newMetrics(store),
	}
}

type Config struct {
	Vnode              string             `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int                `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int                `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	URI                string             `yaml:"uri"                           json:"uri"`
	Timeout            confopt.Duration   `yaml:"timeout,omitempty"             json:"timeout"`
	Databases          matcher.SimpleExpr `yaml:"databases,omitempty"           json:"databases"`
	Functions          FunctionsConfig    `yaml:"functions,omitempty"           json:"functions"`
}

type FunctionsConfig struct {
	TopQueries TopQueriesConfig `yaml:"top_queries,omitempty" json:"top_queries"`
}

type TopQueriesConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

func (c Config) topQueriesTimeout() time.Duration {
	if c.Functions.TopQueries.Timeout == 0 {
		return c.Timeout.Duration()
	}
	return c.Functions.TopQueries.Timeout.Duration()
}

func (c Config) topQueriesLimit() int {
	if c.Functions.TopQueries.Limit <= 0 {
		return 500
	}
	return c.Functions.TopQueries.Limit
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	conn       mongoConn
	dbSelector matcher.Matcher
	handler    funcapi.MethodHandler
	store      metrix.CollectorStore
	metrics    mongoMetrics
	inventory  inventory
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.verifyConfig(); err != nil {
		return fmt.Errorf("config validation: %v", err)
	}

	if err := c.initDatabaseSelector(); err != nil {
		return fmt.Errorf("init database selector: %v", err)
	}

	c.handler = mongofunc.New(funcDeps{c}, mongofunc.Config{
		Disabled: c.Functions.TopQueries.Disabled,
		Timeout:  c.topQueriesTimeout(),
		Limit:    c.topQueriesLimit(),
	})

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	// A successful ping alone does not establish access to the configured commands.
	s, err := c.collect(ctx)
	if err != nil {
		return err
	}
	c.inventory.update(s)
	c.metrics.observeOptional(s.status, true)
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplate }

func (c *Collector) Collect(ctx context.Context) error {
	s, err := c.collect(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		if s.status == nil {
			return err
		}
		c.Limit("mongodb:partial", 1, time.Hour).Warningf("partial collection: %v", err)
	}

	c.inventory.update(s)
	c.metrics.observeServer(s.status)
	c.metrics.observeOptional(s.status, false)
	c.metrics.observeDatabases(c.inventory.databases, s.databases)
	c.metrics.observeMembers(c.inventory.memberPeerCharts, s.replicaSet)
	if c.inventory.sharded {
		c.metrics.observeSharding(c.inventory.shards, s)
	}
	return ctx.Err()
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.handler != nil {
		c.handler.Cleanup(ctx)
	}
	if c.conn == nil {
		return
	}
	if err := c.conn.close(ctx); err != nil {
		c.Warningf("cleanup: error on closing mongo conn: %v", err)
	}
}
