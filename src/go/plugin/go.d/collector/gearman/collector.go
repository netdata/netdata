// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("gearman", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	return &Collector{
		Config: Config{
			Address: "127.0.0.1:4730",
			Timeout: confopt.Duration(time.Second),
		},
		store:           store,
		serverMetrics:   newServerMetrics(meter),
		functionMetrics: newFunctionMetrics(meter),
		newConn:         newGearmanConn,
		functions:       make(map[string]*function),
		chartOwners:     make(map[string]*function),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store           metrix.CollectorStore
	serverMetrics   serverMetrics
	functionMetrics functionMetrics

	newConn func(Config) gearmanConn
	conn    gearmanConn // nil while disconnected

	functions   map[string]*function // by name
	chartOwners map[string]*function // the functions that have charts, by chart key
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.readServerStats(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(context.Context) {
	c.disconnect()
}
