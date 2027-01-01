// SPDX-License-Identifier: GPL-3.0-or-later

package modbus

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/plctag"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("modbus", collectorapi.Creator{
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
	return &Collector{
		Config:    defaultConfig(),
		store:     metrix.NewCollectorStore(),
		newClient: newClient,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store     metrix.CollectorStore
	templates *chartengine.TemplateSet
	metrics   *plctag.Set
	blocks    []block

	newClient func(Config) (client, error)
	client    client
	connected bool
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if err := c.validate(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	cl, err := c.newClient(c.Config)
	if err != nil {
		return fmt.Errorf("init Modbus client: %w", err)
	}
	c.client = cl

	tags := make([]plctag.Config, 0, len(c.Tags))
	for _, tag := range c.Tags {
		tags = append(tags, tag.Config)
	}
	if c.templates, err = plctag.NewTemplateSet("modbus", tags); err != nil {
		return fmt.Errorf("prepare charts: %w", err)
	}
	c.metrics = plctag.NewSet(c.store, tags)
	c.blocks = planBlocks(c.Tags)

	return nil
}

// Check fails when no tag can be read. That is a wrong address or unit ID as often as an unreachable device.
func (c *Collector) Check(ctx context.Context) error {
	result, err := c.poll(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(result.Values) == 0 {
		if err == nil {
			err = errors.New("the device returned no values")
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
	c.metrics.Write(result)
	return nil
}

func (c *Collector) Cleanup(context.Context) { c.disconnect() }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }
