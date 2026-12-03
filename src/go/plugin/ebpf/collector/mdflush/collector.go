// SPDX-License-Identifier: GPL-3.0-or-later

// Package mdflush reports preflush requests delivered to Linux MD arrays.
package mdflush

import (
	"context"
	_ "embed"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	probe "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/mdflush"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed charts.yaml
var charts string

//go:embed config_schema.json
var configSchema string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery int `yaml:"update_every,omitempty" json:"update_every"`
}

func Register(reg collectorapi.Registry) {
	reg.Register("mdflush", collectorapi.Creator{
		Defaults:        collectorapi.Defaults{UpdateEvery: defaultUpdateEvery, Disabled: true},
		InstancePolicy:  collectorapi.InstancePolicySingle,
		CreateV2:        func() collectorapi.CollectorV2 { return newCollector() },
		Config:          func() any { return &Config{} },
		JobConfigSchema: configSchema,
	})
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	arrays         inventory
	requireSupport func() error
	store          metrix.CollectorStore
	meter          metrix.SnapshotMeter
	requests       metrix.SnapshotCounter
}

func newCollector() *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	return &Collector{
		Config:         Config{UpdateEvery: defaultUpdateEvery},
		arrays:         inventory{path: "/sys/block", open: probe.Open},
		requireSupport: probe.Require,
		store:          store,
		meter:          meter,
		requests:       meter.Counter("preflush_requests", metrix.WithFloat(true)),
	}
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return charts }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "mdflush", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error  { return ctx.Err() }
func (c *Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := c.requireSupport(); err != nil {
		return err
	}
	if _, err := c.arrays.sample(ctx); err != nil {
		return err
	}
	ready()
	<-ctx.Done()
	return ctx.Err()
}

func (c *Collector) Collect(ctx context.Context) error {
	sample, err := c.arrays.sample(ctx)
	if err != nil {
		return err
	}
	for _, a := range sample {
		labels := c.meter.LabelSet(metrix.Label{Key: "device", Value: a.name}, metrix.Label{Key: "device_number", Value: a.number})
		c.requests.ObserveTotal(metrix.SampleValue(a.count), labels)
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) { c.arrays.close() }
