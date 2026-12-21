// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ethtool

import (
	"context"
	_ "embed"
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("ethtool", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	return &Collector{
		Config: Config{
			Timeout: confopt.Duration(2 * time.Second),
		},
		store: metrix.NewCollectorStore(),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	ethtool ethtoolCLI

	store     metrix.CollectorStore
	templates *chartengine.TemplateSet
	modules   []*opticalModule // one per configured interface, in configuration order
}

// opticalModule is the transceiver module of one configured interface.
type opticalModule struct {
	iface    string
	meter    metrix.SnapshotMeter
	metrics  *moduleMetrics // nil until the module first reports DDM readings
	disabled bool           // set by the first failed read: the module is not read again
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Init(context.Context) error {
	names := c.interfaceNames()
	if len(names) == 0 {
		return errors.New("config validation: 'optical_interfaces' lists no interfaces")
	}
	if err := c.initModules(names); err != nil {
		return err
	}
	c.ethtool = c.initEthtool()
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.pollModules(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	readings, err := c.pollModules(ctx)
	if err != nil {
		return err
	}
	// A disabled module has no readings: its charts get gaps.
	for _, mod := range c.modules {
		if mod.metrics != nil {
			mod.metrics.write(readings[mod.iface])
		}
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
