// SPDX-License-Identifier: GPL-3.0-or-later

// Package swap counts logical Linux swap requests.
package swap

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/swap"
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
	reg.Register("swap", collectorapi.Creator{
		Defaults:        collectorapi.Defaults{UpdateEvery: defaultUpdateEvery, Disabled: true},
		InstancePolicy:  collectorapi.InstancePolicySingle,
		CreateV2:        func() collectorapi.CollectorV2 { return New(classifiers) },
		Config:          func() any { return &Config{} },
		JobConfigSchema: configSchema,
	})
}

type counters struct {
	read, write metrix.SnapshotCounter
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store           metrix.CollectorStore
	meter           metrix.SnapshotMeter
	host            counters
	scopes          [3]counters
	classifiers     *workload.Service
	scoped          *workload.Subscription
	cgroupAvailable bool
	open            func() (native.Reader, error)
	openScoped      func() (native.ScopedReader, error)
	reader          native.Reader
}

func New(classifiers *workload.Service) *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	c := &Collector{
		Config:      Config{UpdateEvery: defaultUpdateEvery},
		store:       store,
		meter:       meter,
		host:        counters{meter.Counter("swap_reads"), meter.Counter("swap_writes")},
		classifiers: classifiers,
		open:        native.Open,
		openScoped:  native.OpenScoped,
	}
	for i, scope := range [...]string{"app", "cgroup", "service"} {
		c.scopes[i] = counters{meter.Counter(scope + "_swap_reads"), meter.Counter(scope + "_swap_writes")}
	}
	return c
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "swap", &c.Config)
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
			return fmt.Errorf("attach scoped swap probes: %w", err)
		}
		sub, err := c.classifiers.Subscribe(ctx, reader, c.Warningf, "swap")
		if err != nil {
			reader.Close()
			return fmt.Errorf("start swap classification: %w", err)
		}
		c.reader, c.scoped = reader, sub
		err = reader.CgroupAttribution()
		c.cgroupAvailable = err == nil
		if err != nil {
			c.Warningf("swap memory cgroup attribution is unavailable: %v", err)
		}
		ready()
		return sub.Run()
	}

	reader, err := c.open()
	if err != nil {
		return fmt.Errorf("attach swap probes: %w", err)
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
		return errors.New("swap probes are not attached")
	}
	if c.scoped != nil {
		return c.scoped.Collect(func() error { return c.collectHost(ctx) }, c.observeScope)
	}
	return c.collectHost(ctx)
}

func (c *Collector) collectHost(ctx context.Context) error {
	sample, err := c.reader.Read()
	if err != nil {
		return fmt.Errorf("read swap counters: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.host.read.ObserveTotal(metrix.SampleValue(sample.ReadCalls))
	c.host.write.ObserveTotal(metrix.SampleValue(sample.WriteCalls))
	return nil
}

func (c *Collector) observeScope(s workload.Series) {
	if s.Class != workload.Application && !c.cgroupAvailable {
		return
	}
	labels := c.meter.LabelSet(s.Labels...)
	m := c.scopes[s.Class]
	m.read.ObserveTotal(metrix.SampleValue(s.Total(process.SwapRead)), labels)
	m.write.ObserveTotal(metrix.SampleValue(s.Total(process.SwapWrite)), labels)
}

func (c *Collector) Cleanup(context.Context) {
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
		c.scoped = nil
	}
}
