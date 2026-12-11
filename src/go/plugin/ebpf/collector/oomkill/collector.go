// SPDX-License-Identifier: GPL-3.0-or-later

// Package oomkill counts tasks marked as victims by the Linux OOM killer.
package oomkill

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/oomkill"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed charts.yaml
var chartTemplate string

//go:embed config_schema.json
var configSchema string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery int  `yaml:"update_every,omitempty" json:"update_every"`
	CollectPIDs bool `yaml:"collect_pids,omitempty" json:"collect_pids"`
}

func Register(reg collectorapi.Registry, classifiers *workload.Service) {
	reg.Register("oomkill", collectorapi.Creator{
		Defaults:        collectorapi.Defaults{UpdateEvery: defaultUpdateEvery, Disabled: true},
		InstancePolicy:  collectorapi.InstancePolicySingle,
		StoreFirst:      true,
		CreateV2:        func() collectorapi.CollectorV2 { return New(classifiers) },
		Config:          func() any { return &Config{} },
		JobConfigSchema: configSchema,
	})
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store               metrix.CollectorStore
	meter               metrix.SnapshotMeter
	host                metrix.SnapshotCounter
	scopes              [3]metrix.SnapshotCounter
	classifiers         *workload.Service
	scoped              *workload.Subscription
	open                func() (native.Reader, error)
	openScoped          func() (native.ScopedReader, error)
	reader              native.Reader
	hostBaselineSamples uint8
}

func New(classifiers *workload.Service) *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	c := &Collector{
		Config:      Config{UpdateEvery: defaultUpdateEvery},
		store:       store,
		meter:       meter,
		host:        meter.Counter("oom_victims"),
		classifiers: classifiers,
		open:        native.Open,
		openScoped:  native.OpenScoped,
	}
	for i, scope := range [...]string{"app", "cgroup", "service"} {
		c.scopes[i] = meter.Counter(scope + "_oom_victims")
	}
	return c
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "oomkill", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error {
	if c.UpdateEvery <= 0 {
		return errors.New("update_every must be positive")
	}
	return ctx.Err()
}

func (c *Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.CollectPIDs {
		reader, err := c.openScoped()
		if err != nil {
			return fmt.Errorf("attach scoped OOM victim probes: %w", err)
		}
		sub, err := c.classifiers.Subscribe(ctx, reader, c.Warningf, "oomkill")
		if err != nil {
			reader.Close()
			return fmt.Errorf("start OOM victim classification: %w", err)
		}
		c.reader, c.scoped = reader, sub
		ready()
		return sub.Run()
	}

	reader, err := c.open()
	if err != nil {
		return fmt.Errorf("attach OOM victim probes: %w", err)
	}
	if err := ctx.Err(); err != nil {
		reader.Close()
		return err
	}
	c.reader = reader
	ready()
	<-ctx.Done()
	return ctx.Err()
}

func (c *Collector) Collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.reader == nil {
		return errors.New("OOM victim probes are not attached")
	}
	if c.scoped != nil {
		return c.scoped.CollectWithBaselines(func() error { return c.collectHost(ctx) }, c.observeScope)
	}
	return c.collectHost(ctx)
}

func (c *Collector) collectHost(ctx context.Context) error {
	total, err := c.reader.Read()
	if err != nil {
		return fmt.Errorf("read OOM victim counter: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A new attachment can reuse the host chart after a long gap. The
	// cumulative kernel counter retains marks observed before the first sample.
	if c.hostBaselineSamples < workload.CounterBaselineSamples {
		total = 0
		c.hostBaselineSamples++
	}
	c.host.ObserveTotal(metrix.SampleValue(total))
	return nil
}

func (c *Collector) observeScope(s workload.Series) {
	labels := c.meter.LabelSet(s.Labels...)
	c.scopes[s.Class].ObserveTotal(metrix.SampleValue(s.Total(process.OOMVictim)), labels)
}

func (c *Collector) Cleanup(context.Context) {
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
		c.scoped = nil
		c.hostBaselineSamples = 0
	}
}
