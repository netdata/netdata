// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"database/sql"
	_ "embed"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/sql/sqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("sql", collectorapi.Creator{
		CreateV2:          func() collectorapi.CollectorV2 { return New() },
		JobConfigSchema:   configSchema,
		Config:            func() any { return &Config{} },
		InstanceFunctions: instanceFunctions,
		MethodHandler:     functionHandler,
	})
}

func New() *Collector {
	return &Collector{
		Config: Config{
			Driver:  driverMySQL,
			Timeout: confopt.Duration(time.Second * 5),
		},
		store: metrix.NewCollectorStore(),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store     metrix.CollectorStore
	templates *chartengine.TemplateSet

	queries []*query
	blocks  []*metricBlock

	dbMu               sync.RWMutex // Functions hold the read lock while they use db
	db                 *sql.DB
	azureTokenProvider *cloudauth.TokenProvider

	funcHandler     funcapi.MethodHandler
	funcCtx         context.Context // canceled by Cleanup
	cancelFunctions context.CancelFunc
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Init(context.Context) error {
	if err := c.Config.validate(); err != nil {
		return err
	}
	if err := c.initAzureTokenProvider(); err != nil {
		return err
	}
	if err := c.initMetrics(); err != nil {
		return err
	}

	c.funcCtx, c.cancelFunctions = context.WithCancel(context.Background())
	c.funcHandler = sqlfunc.New(functionDeps{
		collector: c,
	}, c.Functions, c.Timeout.Duration())

	return nil
}

// Check runs the configured queries without publishing values. The row groups it finds are
// kept: one that is gone by the first collection still gets its charts, with a gap.
func (c *Collector) Check(ctx context.Context) error {
	return c.readQueries(ctx)
}

func (c *Collector) Collect(ctx context.Context) error {
	if c.FunctionOnly {
		return nil
	}
	return c.collect(ctx)
}

func (c *Collector) Cleanup(ctx context.Context) {
	if c.funcHandler != nil {
		c.funcHandler.Cleanup(ctx)
	}

	// Cancel running Functions first: they hold the read lock until their query returns.
	if c.cancelFunctions != nil {
		c.cancelFunctions()
	}

	c.dbMu.Lock()
	defer c.dbMu.Unlock()

	if c.db != nil {
		_ = c.db.Close()
		c.db = nil
	}
}
