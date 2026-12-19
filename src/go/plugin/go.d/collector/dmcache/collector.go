// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("dmcache", collectorapi.Creator{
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
		store: metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(1), metrix.WithDescriptorGraceCycles(0)),
	}
}

type Config struct {
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	exec      dmsetupCli
	store     metrix.CollectorStore
	metrics   map[string]*deviceMetrics
	catalog   *charttpl.Spec
	templates *chartengine.TemplateSet
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet {
	return c.templates
}

func (c *Collector) Init(context.Context) error {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode dmcache charts: %w", err)
	}
	c.catalog = spec
	c.exec = c.initDmsetupCLI()
	return c.setDevices(nil)
}

func (c *Collector) Check(ctx context.Context) error {
	devices, err := c.readDevices(ctx)
	if err != nil {
		return err
	}
	if len(devices) == 0 {
		return errors.New("no dm-cache devices found")
	}
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	devices, err := c.readDevices(ctx)
	if err != nil {
		return err
	}
	// A complete empty report retires the last device's charts.
	if !c.hasDevices(devices) {
		if err := c.setDevices(devices); err != nil {
			return err
		}
	}
	for name, dev := range devices {
		c.metrics[name].write(dev)
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
