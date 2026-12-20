// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("supervisord", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	// Each successful poll returns every process. A process or group missing from it is gone: its series and
	// descriptors are retired at once, together with the charts of a missing group.
	store := metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(1), metrix.WithDescriptorGraceCycles(0))
	meter := store.Write().SnapshotMeter("")
	return &Collector{
		Config:  defaultConfig(),
		store:   store,
		meter:   meter,
		summary: newProcessCountsGauge(meter, summaryMetricPrefix),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	client supervisorClient

	store     metrix.CollectorStore
	meter     metrix.SnapshotMeter
	summary   metrix.SnapshotMeasureSetGauge
	groups    map[string]groupMetrics // by process group name
	templates *chartengine.TemplateSet
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(ctx context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("check configuration: %w", err)
	}

	client, err := c.initClient(ctx)
	if err != nil {
		return fmt.Errorf("init Supervisor client: %w", err)
	}
	c.client = client

	// The summary chart exists before the first poll; group charts follow the polls.
	return c.setGroups(nil)
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.client.getAllProcessInfo(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	processes, err := c.client.getAllProcessInfo(ctx)
	if err != nil {
		return err
	}
	return c.collectProcesses(processes)
}

func (c *Collector) Cleanup(context.Context) {
	if c.client != nil {
		c.client.closeIdleConnections()
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }
