// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	_ "embed"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/redis/redisfunc"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	redis.SetLogger(noopLogger{})

	collectorapi.Register("redis", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: redisfunc.Methods,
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
			Address:     "redis://@localhost:6379",
			Timeout:     confopt.Duration(time.Second),
			PingSamples: 5,
			Functions: redisfunc.FunctionsConfig{
				TopQueries: redisfunc.TopQueriesConfig{
					Limit: redisfunc.DefaultTopQueriesLimit,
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

	// Init and Cleanup replace rdb while Functions may be running, so they hold rdbMu and Functions read it through
	// currentClient. Collection never overlaps Init or Cleanup and reads it directly.
	rdbMu sync.RWMutex
	rdb   redisClient

	funcRouter funcapi.MethodHandler

	server string // set from the first INFO reply, see identifyServer

	// Set by noteFeatures and kept for the life of the job.
	usedAOF    bool
	wasReplica bool

	garnetKeyspace garnetKeyspaceCache
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %v", err)
	}

	rdb, err := c.newRedisClient(ctx)
	if err != nil {
		return fmt.Errorf("init redis client: %v", err)
	}
	c.setClient(rdb)

	funcCfg := c.Functions
	funcCfg.Timeout = c.Timeout
	c.funcRouter = redisfunc.NewRouter(funcDeps{c}, funcCfg)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	reply, err := c.queryInfo(ctx)
	if err != nil {
		return err
	}
	c.noteFeatures(parseInfo(c.server, reply))
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.funcRouter != nil {
		c.funcRouter.Cleanup(ctx)
	}
	// The address is not logged: it may embed credentials.
	if err := c.closeClient(); err != nil {
		c.Warningf("cleanup: error on closing redis client: %v", err)
	}
}
