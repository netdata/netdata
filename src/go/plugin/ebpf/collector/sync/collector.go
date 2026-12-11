// SPDX-License-Identifier: GPL-3.0-or-later

// Package sync reports host-wide Linux synchronization syscall activity.
package sync

import (
	"context"
	_ "embed"
	"fmt"
	"strings"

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
	reg.Register("sync", collectorapi.Creator{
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
	return &Collector{
		Config: Config{UpdateEvery: defaultUpdateEvery},
		store:  store,
		meter:  meter,
		calls:  meter.Counter("sync_calls"),
		open:   syscalls.OpenSync,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store metrix.CollectorStore
	meter metrix.SnapshotMeter
	calls metrix.SnapshotCounter
	open  func() (syscalls.Reader, error)

	reader              syscalls.Reader
	checkedAvailability bool
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "sync", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error  { return ctx.Err() }
func (c *Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reader, err := c.open()
	if err != nil {
		return fmt.Errorf("attach synchronization probes: %w", err)
	}
	if err := ctx.Err(); err != nil {
		reader.Close()
		return err
	}

	// Cleanup closes the reader after the runner and in-flight collection exit.
	c.reader = reader
	c.checkedAvailability = false
	ready()
	<-ctx.Done()
	return ctx.Err()
}

func (c *Collector) Collect(ctx context.Context) error {
	snapshot, err := syscalls.ReadSnapshot(ctx, c.reader)
	if err != nil {
		return fmt.Errorf("read synchronization counters: %w", err)
	}

	var unavailable []string
	for _, name := range syscalls.SyncNames() {
		counts, ok := snapshot[name]
		if !ok {
			if !c.checkedAvailability {
				unavailable = append(unavailable, name)
			}
			continue
		}
		labels := c.meter.LabelSet(metrix.Label{Key: "syscall", Value: name})
		c.calls.ObserveTotal(metrix.SampleValue(counts.Calls), labels)
	}
	// The set of attached hooks is fixed for the lifetime of the reader.
	if len(unavailable) > 0 {
		c.Warningf("synchronization probes unavailable on this kernel: %s", strings.Join(unavailable, ", "))
	}
	c.checkedAvailability = true
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
}
