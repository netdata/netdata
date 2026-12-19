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
		// Each successful poll reports every cache device. A device missing from it is gone: its series and
		// descriptors are retired at once, together with its charts. A failed cache reports no counters: their
		// series are retired too, but its charts stay while the poll still reports the device.
		store: metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(1), metrix.WithDescriptorGraceCycles(0)),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	dmsetup dmsetupCLI

	store        metrix.CollectorStore
	deviceCharts *charttpl.Spec            // charts.yaml: the charts of one device
	metrics      map[string]*deviceMetrics // instruments of the charted devices, by name
	templates    *chartengine.TemplateSet
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Init(context.Context) error {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode device charts: %w", err)
	}
	c.deviceCharts = spec
	c.dmsetup = c.initDmsetup()

	// No charts until the first poll reports a device.
	return c.setDevices(nil)
}

func (c *Collector) Check(ctx context.Context) error {
	devices, err := c.queryDevices(ctx)
	if err != nil {
		return err
	}
	if len(devices) == 0 {
		return errors.New("no dm-cache devices found")
	}
	return nil
}

func (c *Collector) Collect(ctx context.Context) error {
	devices, err := c.queryDevices(ctx)
	if err != nil {
		return err
	}
	return c.collectDevices(devices)
}

func (c *Collector) Cleanup(context.Context) {}
