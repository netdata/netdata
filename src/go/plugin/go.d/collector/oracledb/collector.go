// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"context"
	"database/sql"
	_ "embed"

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

	// db is the job's connection pool. Collection and the Functions share it for the life of the job.
	db         *sql.DB
	funcRouter funcapi.MethodHandler

	// sysMetricsQuery reads the system metrics of the job's container. The first poll chooses it.
	sysMetricsQuery string

	// probe is what Check read. The first successful poll charts its wait classes and tablespaces even when it
	// does not read them itself.
	probe *snapshot
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return err
	}
	// A test sets db before Init.
	if c.db == nil {
		db, err := openDB(c.DSN)
		if err != nil {
			return err
		}
		c.db = db
	}
	c.funcRouter = oracledbfunc.NewRouter(c.db, c.Functions, c.Timeout)
	return nil
}

// Check runs all four queries because each view can need a different grant.
func (c *Collector) Check(ctx context.Context) error {
	if err := c.ping(ctx); err != nil {
		return err
	}
	s, err := c.collect(ctx)
	if err != nil {
		return err
	}
	c.probe = s
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	s, err := c.collect(ctx)
	if err != nil {
		return err
	}
	if c.probe != nil {
		s.addMissingEntities(c.probe)
		c.probe = nil
	}
	c.metrics.write(s)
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
	c.probe = nil
}
