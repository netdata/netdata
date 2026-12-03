// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
	"context"
	_ "embed"
	"fmt"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var chartTemplate string

func init() {
	collectorapi.Register("ioping", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults:        collectorapi.Defaults{UpdateEvery: 1},
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

type Config struct {
	Vnode       string           `yaml:"vnode,omitempty" json:"vnode"`
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Destination string           `yaml:"destination" json:"destination"`
	Mode        string           `yaml:"mode" json:"mode"`
	RequestSize confopt.ByteSize `yaml:"request_size" json:"request_size"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	latency metrix.SnapshotGauge
	probe   *probe
}

func New() *Collector {
	return &Collector{
		Config: Config{UpdateEvery: 1, Mode: "read", RequestSize: 4 * confopt.KiB},
		store:  metrix.NewCollectorStore(),
	}
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	if c.UpdateEvery < 1 {
		return fmt.Errorf("update_every must be positive")
	}
	if !filepath.IsAbs(c.Destination) {
		return fmt.Errorf("destination must be an absolute path")
	}
	if c.Mode != "read" && c.Mode != "write" {
		return fmt.Errorf("mode must be read or write")
	}
	if c.RequestSize < 1 || c.RequestSize > maxRequestSize {
		return fmt.Errorf("request_size must be between 1 byte and %s", confopt.ByteSize(maxRequestSize))
	}

	meter := c.store.Write().SnapshotMeter("").Vec("destination", "mode", "request_size")
	c.latency = meter.Gauge("latency_ns").WithLabelValues(c.Destination, c.Mode, c.RequestSize.String())
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return checkTarget(ctx, c.Destination, int(c.RequestSize), c.Mode)
}

func (c *Collector) Collect(ctx context.Context) error {
	if c.probe == nil {
		p, err := openProbe(ctx, c.Destination, int(c.RequestSize), c.Mode)
		if err != nil {
			return err
		}
		c.probe = p
	}
	elapsed, err := c.probe.measure(ctx)
	if err != nil {
		// Reopen on the next cycle so a replaced or recovered target can resume.
		c.Cleanup(ctx)
		return err
	}
	c.latency.Observe(float64(elapsed.Nanoseconds()))
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.probe != nil {
		if err := c.probe.close(); err != nil {
			c.Warningf("closing probe: %v", err)
		}
		c.probe = nil
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }
