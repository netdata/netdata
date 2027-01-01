// SPDX-License-Identifier: GPL-3.0-or-later

package s7

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/plctag"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("s7", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		Defaults: collectorapi.Defaults{
			// Controllers have little time to spare for communication.
			UpdateEvery: 10,
			// A machine that is switched off when Netdata starts is monitored once it is on.
			AutoDetectionRetry: 60,
		},
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: defaultConfig(),
		store:  store,
		cpu: store.Write().SnapshotMeter("").StateSet("cpu_status",
			metrix.WithStateSetStates("running", "stopped")),
		newClient: newClient,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store     metrix.CollectorStore
	templates *chartengine.TemplateSet
	tags      *plctag.Set
	cpu       metrix.StateSetInstrument
	blocks    []block

	newClient   func(Config) client
	client      client
	connected   bool
	noCPUStatus bool // the controller refused to report it on this connection
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if err := c.validate(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	tags := make([]plctag.Config, 0, len(c.Tags))
	for _, tag := range c.Tags {
		tags = append(tags, tag.Config)
	}
	var err error
	if c.blocks, err = planBlocks(c.Tags); err != nil {
		return err
	}
	if c.templates, err = plctag.NewTemplateSet("s7", tags, cpuCharts()); err != nil {
		return fmt.Errorf("prepare charts: %w", err)
	}
	c.tags = plctag.NewSet(c.store, tags)
	c.client = c.newClient(c.Config)

	return nil
}

// Check fails when no tag can be read. That is a wrong address, slot or access setting as often as an unreachable
// controller.
func (c *Collector) Check(ctx context.Context) error {
	result, err := c.poll(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(result.Values) == 0 {
		if err == nil {
			err = errors.New("the controller returned no values")
		}
		return err
	}
	if err != nil {
		c.Warningf("some tags cannot be read: %v", err)
	}
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	result, err := c.poll(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		c.Limit("poll", 1, time.Hour).Warningf("poll: %v", err)
	}
	c.tags.Write(result.Poll)
	if result.cpu != cpuUnknown {
		c.cpu.ObserveStateSet(metrix.StateSetPoint{
			States: map[string]bool{
				"running": result.cpu == cpuRunning,
				"stopped": result.cpu == cpuStopped,
			},
		})
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) { c.disconnect() }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func cpuCharts() charttpl.Group {
	return charttpl.Group{
		Family:  "CPU",
		Metrics: []string{"cpu_status"},
		Charts: []charttpl.Chart{{
			Title:   "CPU Status",
			Context: "cpu_status",
			Units:   "status",
			Type:    "stacked",
			Dimensions: []charttpl.Dimension{
				{
					Selector: `cpu_status{cpu_status="running"}`,
					Name:     "running",
				},
				{
					Selector: `cpu_status{cpu_status="stopped"}`,
					Name:     "stopped",
				},
			},
		}},
	}
}
