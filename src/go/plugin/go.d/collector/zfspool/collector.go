// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"context"
	_ "embed"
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
	collectorapi.Register("zfspool", collectorapi.Creator{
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
			BinaryPath: "/usr/bin/zpool",
			Timeout:    confopt.Duration(time.Second * 2),
		},
		store: metrix.NewCollectorStore(metrix.WithExpireAfterSuccessCycles(1), metrix.WithDescriptorGraceCycles(0)),
	}
}

type Config struct {
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration `yaml:"timeout,omitempty"      json:"timeout"`
	BinaryPath  string           `yaml:"binary_path,omitempty"  json:"binary_path"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	exec  zpoolCli
	store metrix.CollectorStore
	spec  *charttpl.Spec

	retention metrix.DescriptorRetention
	current   inventory
	previous  inventory
	changedAt uint64
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.current.templates }

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	zpoolExec, err := c.initZPoolCLIExec()
	if err != nil {
		return fmt.Errorf("zpool exec initialization: %w", err)
	}
	c.exec = zpoolExec

	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode zfspool charts: %w", err)
	}
	c.spec = spec

	// Each scan writes every active instrument, including explicit gaps. The
	// store retires omitted descriptors after exactly one successful commit.
	retention, ok := c.store.(metrix.DescriptorRetention)
	if !ok || retention.DescriptorRetentionWindow() != 1 {
		return fmt.Errorf("zfspool requires one-cycle descriptor retention")
	}
	c.retention = retention
	return c.setCharts(nil, nil)
}

func (c *Collector) Check(ctx context.Context) error {
	pools, vdevs, err := c.query(ctx)
	if err != nil {
		return err
	}
	// Remember the detected devices in case the first scheduled scan is incomplete.
	return c.setCharts(pools, vdevs)
}

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx)
}

func (c *Collector) Cleanup(context.Context) {}
