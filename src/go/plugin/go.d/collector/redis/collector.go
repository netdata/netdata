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
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/redis/redisfunc"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	// The collector reports client errors itself; go-redis must not write to stderr.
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

type noopLogger struct{}

func (noopLogger) Printf(context.Context, string, ...any) {}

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
		garnetKeyspace: garnetKeyspaceCache{
			refreshEvery: garnetKeyspaceRefreshEvery,
		},
	}
}

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	Username           string           `yaml:"username,omitempty"            json:"username"`
	Password           string           `yaml:"password,omitempty"            json:"password"`
	tlscfg.TLSConfig   `yaml:",inline" json:""`
	PingSamples        int                       `yaml:"ping_samples"                  json:"ping_samples"`
	Functions          redisfunc.FunctionsConfig `yaml:"functions,omitempty"           json:"functions"`
}

type (
	Collector struct {
		collectorapi.Base
		Config `yaml:",inline" json:""`

		store   metrix.CollectorStore
		metrics *collectorMetrics

		// rdb is replaced by Init and Cleanup, which never overlap collection. Functions run
		// concurrently and read it through currentClient, so replacements hold rdbMu.
		rdbMu sync.RWMutex
		rdb   redisClient

		funcRouter funcapi.MethodHandler

		server string // set from the first INFO response, see extractServerVersion

		// Optional chart capabilities persist once observed, including during Check.
		seenAOF        bool
		seenReplica    bool
		garnetKeyspace garnetKeyspaceCache
	}
	redisClient interface {
		Info(ctx context.Context, section ...string) *redis.StringCmd
		Ping(context.Context) *redis.StatusCmd
		SlowLogGet(ctx context.Context, num int64) *redis.SlowLogCmd
		Close() error
	}
)

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %v", err)
	}

	rdb, err := c.initRedisClient(ctx)
	if err != nil {
		return fmt.Errorf("init redis client: %v", err)
	}
	c.setClient(rdb)

	funcCfg := c.Functions
	funcCfg.Timeout = c.Timeout
	deps := funcDepsAdapter{
		collector: c,
	}
	c.funcRouter = redisfunc.NewRouter(deps, funcCfg)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	info, err := c.readInfo(ctx)
	if err != nil {
		return err
	}
	// Remember optional charts discovered before the first scheduled poll.
	c.parseInfo(info, true)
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
