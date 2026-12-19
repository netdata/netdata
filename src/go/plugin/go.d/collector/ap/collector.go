// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ap

import (
	"context"
	_ "embed"
	"errors"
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
	collectorapi.Register("ap", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			BinaryPath: "/usr/sbin/iw",
			Timeout:    confopt.Duration(time.Second * 2),
		},
		store:   store,
		metrics: newAPMetrics(store),
	}
}

type Config struct {
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	BinaryPath  string           `yaml:"binary_path,omitempty" json:"binary_path"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics apMetrics
	exec    iwBinary
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	iw, err := c.initIwExec()
	if err != nil {
		return fmt.Errorf("iw exec initialization: %w", err)
	}
	c.exec = iw

	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore {
	return c.store
}

func (c *Collector) ChartTemplateYAML() string {
	return chartTemplateYAML
}

func (c *Collector) Check(ctx context.Context) error {
	ifaces, err := c.poll(ctx)
	if err != nil {
		return err
	}
	for _, iface := range ifaces {
		if iface.stats.hasMetrics() {
			return nil
		}
	}
	return errors.New("no metrics collected")
}

func (c *Collector) Collect(ctx context.Context) error {
	ifaces, err := c.poll(ctx)
	if err != nil {
		return err
	}
	// A successful empty station dump still confirms the interface exists.
	for _, iface := range ifaces {
		c.metrics.observe(iface)
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
