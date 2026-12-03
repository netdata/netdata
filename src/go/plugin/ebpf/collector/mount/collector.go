// SPDX-License-Identifier: GPL-3.0-or-later

// Package mount reports host-wide Linux mount and unmount calls and errors.
package mount

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/syscalls"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed charts.yaml
var chartTemplate string

//go:embed config_schema.json
var configSchema string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery int `yaml:"update_every,omitempty" json:"update_every"`
}

func Register(reg collectorapi.Registry) {
	reg.Register("mount", collectorapi.Creator{
		Defaults: collectorapi.Defaults{
			UpdateEvery: defaultUpdateEvery,
			Disabled:    true,
		},
		InstancePolicy:  collectorapi.InstancePolicySingle,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		JobConfigSchema: configSchema,
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	c := &Collector{
		Config: Config{UpdateEvery: defaultUpdateEvery},
		store:  store,
		open:   syscalls.OpenMount,
	}
	for i, name := range [...]string{"mount", "umount"} {
		c.counters[i] = syscallCounters{
			name:   name,
			calls:  meter.Counter(name + "_calls"),
			errors: meter.Counter(name + "_errors"),
		}
	}
	return c
}

type syscallCounters struct {
	name   string
	calls  metrix.SnapshotCounter
	errors metrix.SnapshotCounter
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store    metrix.CollectorStore
	counters [2]syscallCounters
	open     func() (syscalls.Reader, error)
	reader   syscalls.Reader
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "mount", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error  { return ctx.Err() }
func (c *Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reader, err := c.open()
	if err != nil {
		return fmt.Errorf("attach mount probes: %w", err)
	}
	if err := ctx.Err(); err != nil {
		reader.Close()
		return err
	}

	// Cleanup closes the reader after the runner and in-flight collection exit.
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
		return errors.New("mount probes are not attached")
	}
	snapshot, readErr := c.reader.Read()
	if err := ctx.Err(); err != nil {
		return err
	}
	if readErr != nil {
		return fmt.Errorf("read mount counters: %w", readErr)
	}
	for _, counter := range c.counters {
		counts, ok := snapshot[counter.name]
		if !ok {
			return fmt.Errorf("read mount counters: missing %s counters", counter.name)
		}
		counter.calls.ObserveTotal(metrix.SampleValue(counts.Calls))
		counter.errors.ObserveTotal(metrix.SampleValue(counts.Errors))
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
}
