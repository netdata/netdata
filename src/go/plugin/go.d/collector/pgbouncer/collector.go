// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var chartTemplateYAML string

func init() {
	collectorapi.Register("pgbouncer", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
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

	db             *sql.DB
	versionChecked bool

	// postgresNames are the PostgreSQL databases of the last successful poll, by PgBouncer database.
	postgresNames map[string]string
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.collect(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	s, err := c.collect(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(s)
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Cleanup(context.Context) {
	if c.db != nil {
		if err := c.db.Close(); err != nil {
			c.Warningf("cleanup: closing PgBouncer connection: %v", err)
		}
		c.db = nil
	}
	c.versionChecked = false
	c.postgresNames = nil
}
