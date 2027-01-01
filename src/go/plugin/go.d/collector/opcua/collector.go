// SPDX-License-Identifier: GPL-3.0-or-later

package opcua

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
	collectorapi.Register("opcua", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		Defaults: collectorapi.Defaults{
			// The server may have to ask controllers, which have little time to spare for communication.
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
		server: newServerMetrics(store),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store     metrix.CollectorStore
	templates *chartengine.TemplateSet
	tags      *plctag.Set
	server    *serverMetrics

	conn *connection // nil while not connected
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if err := c.validate(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}
	if c.SecurityMode == modeNone && c.Username != "" {
		c.Warning("the connection is not encrypted: anyone on the network can read the values, and the password too unless the server asks for an encrypted one")
	}

	tags := make([]plctag.Config, 0, len(c.Tags))
	for _, tag := range c.Tags {
		tags = append(tags, tag.Config)
	}
	templates, err := plctag.NewTemplateSet("opcua", tags, serverCharts())
	if err != nil {
		return fmt.Errorf("prepare charts: %w", err)
	}
	c.templates = templates
	c.tags = plctag.NewSet(c.store, tags)

	return nil
}

// Check fails when no tag can be read, which a wrong node ID or missing access rights cause.
func (c *Collector) Check(ctx context.Context) error {
	result, err := c.poll(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(result.Values) == 0 {
		if err == nil {
			err = errors.New("the server returned no values")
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
	c.server.write(result, time.Now())
	return nil
}

func (c *Collector) Cleanup(context.Context) { c.disconnect() }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }
