// SPDX-License-Identifier: GPL-3.0-or-later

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

type Config struct {
	UpdateEvery     int              `yaml:"update_every,omitempty"       json:"update_every"`
	Timeout         confopt.Duration `yaml:"timeout,omitempty"            json:"timeout"`
	OpticInterfaces string           `yaml:"optical_interfaces,omitempty" json:"optical_interfaces"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	exec      ethtoolCli
	store     metrix.CollectorStore
	templates *chartengine.TemplateSet
	modules   map[string]*opticalModule
}

type opticalModule struct {
	meter   metrix.SnapshotMeter
	metrics *moduleMetrics
	ignored bool
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Init(context.Context) error {
	if c.OpticInterfaces == "" {
		return errors.New("config validation: no optic interfaces specified")
	}
	if err := c.initModules(); err != nil {
		return err
	}
	c.exec = newEthtoolExec(c.Timeout.Duration(), c.Logger)
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.pollModules(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	reports, err := c.pollModules(ctx)
	if err != nil {
		return err
	}
	// A failed module stays disabled for the job but its charts still receive gaps.
	for iface, mod := range c.modules {
		if mod.metrics != nil {
			mod.metrics.write(reports[iface])
		}
	}
	return ctx.Err()
}

func (c *Collector) Cleanup(context.Context) {}
