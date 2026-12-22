// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"sync"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/proxysql/proxysqlfunc"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var chartTemplateYAML string

func init() {
	collectorapi.Register("proxysql", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: proxysqlfunc.Methods,
		MethodHandler: func(job collectorapi.RuntimeJob) funcapi.MethodHandler {
			c, ok := job.Collector().(*Collector)
			if !ok {
				return nil
			}
			return c.handler
		},
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config:  defaultConfig(),
		store:   store,
		metrics: newMetrics(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics *metrics
	handler funcapi.MethodHandler

	// dbMu guards db against the Top Queries Function, which reads it from another goroutine.
	dbMu           sync.Mutex
	db             *sql.DB
	versionChecked bool
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}
	c.handler = proxysqlfunc.New(funcDeps{c}, proxysqlfunc.Config{
		Disabled: c.Functions.TopQueries.Disabled,
		Timeout:  c.topQueriesTimeout(),
		Limit:    c.topQueriesLimit(),
	})
	return nil
}

// Check reads the same tables as Collect and discards the rows: the metric store takes writes only inside a
// collection cycle.
func (c *Collector) Check(ctx context.Context) error {
	return c.collect(ctx, false)
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx, true)
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Cleanup(ctx context.Context) {
	if c.handler != nil {
		c.handler.Cleanup(ctx)
	}
	c.dbMu.Lock()
	db := c.db
	c.db = nil
	c.dbMu.Unlock()
	c.versionChecked = false
	if db != nil {
		if err := db.Close(); err != nil {
			c.Warningf("cleanup: close the ProxySQL connection: %v", err)
		}
	}
}
