// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/oracledb/oracledbfunc"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var chartTemplateYAML string

func init() {
	collectorapi.Register("oracledb", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: oracledbfunc.Methods,
		MethodHandler:   oracledbFunctionHandler,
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
	metrics metrics

	db         *sql.DB
	funcRouter funcapi.MethodHandler
	detected   *snapshot
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if err := c.validateDSN(); err != nil {
		return err
	}
	// sql.Open creates the pool without dialing. Functions and collection share it for the life of the job.
	if c.db == nil {
		db, err := sql.Open("oracle", c.DSN)
		if err != nil {
			return fmt.Errorf("open Oracle connection pool: %w", err)
		}
		db.SetConnMaxLifetime(10 * time.Minute)
		c.db = db
	}
	c.funcRouter = oracledbfunc.NewRouter(c.db, c.Functions, c.Timeout)
	return nil
}

// Check needs all four queries because each view can require a different grant.
func (c *Collector) Check(ctx context.Context) error {
	pingCtx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	err := c.db.PingContext(pingCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("ping Oracle: %w", err)
	}
	s, err := c.collect(ctx)
	if err != nil {
		return err
	}
	c.detected = &snapshot{
		waitClasses: s.waitClasses,
		tablespaces: s.tablespaces,
	}
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	s, err := c.collect(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(s, c.detected)
	c.detected = nil
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Cleanup(ctx context.Context) {
	if c.funcRouter != nil {
		c.funcRouter.Cleanup(ctx)
	}
	if c.db != nil {
		if err := c.db.Close(); err != nil {
			c.Errorf("cleanup: error on closing connection: %v", err)
		}
		c.db = nil
	}
	c.detected = nil
}

func oracledbFunctionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.funcRouter
}
