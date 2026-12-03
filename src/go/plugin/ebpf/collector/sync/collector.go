// SPDX-License-Identifier: GPL-3.0-or-later

// Package sync reports host-wide Linux synchronization syscall activity.
package sync

import (
	"context"
	_ "embed"
	"errors"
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
	UpdateEvery int      `yaml:"update_every,omitempty" json:"update_every"`
	Syscalls    []string `yaml:"syscalls" json:"syscalls"`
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
	names := syscalls.SyncNames()
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	calls := make(map[string]metrix.SnapshotCounter, len(names))
	for _, name := range names {
		calls[name] = meter.Counter(name + "_calls")
	}
	return &Collector{
		Config: Config{UpdateEvery: defaultUpdateEvery, Syscalls: names},
		store:  store,
		calls:  calls,
		open:   syscalls.OpenSync,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store metrix.CollectorStore
	calls map[string]metrix.SnapshotCounter
	open  func([]string) (syscalls.Reader, error)

	reader              syscalls.Reader
	checkedAvailability bool
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "sync", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error {
	if len(c.Syscalls) == 0 {
		return errors.New("syscalls must contain at least one syscall")
	}
	seen := make(map[string]bool, len(c.calls))
	for i, name := range c.Syscalls {
		if _, ok := c.calls[name]; !ok {
			return fmt.Errorf("unsupported syscall at syscalls[%d]. Choose from %s", i, strings.Join(syscalls.SyncNames(), ", "))
		}
		if seen[name] {
			return fmt.Errorf("duplicate syscall %q", name)
		}
		seen[name] = true
	}
	return ctx.Err()
}

func (c *Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reader, err := c.open(c.Syscalls)
	if err != nil {
		return fmt.Errorf("attach synchronization probes for %s: %w", strings.Join(c.Syscalls, ", "), err)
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
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.reader == nil {
		return errors.New("synchronization probes are not attached")
	}
	snapshot, readErr := c.reader.Read()
	if err := ctx.Err(); err != nil {
		return err
	}
	if readErr != nil {
		return fmt.Errorf("read synchronization counters: %w", readErr)
	}

	var unavailable []string
	for _, name := range c.Syscalls {
		counts, ok := snapshot[name]
		if !ok {
			if !c.checkedAvailability {
				unavailable = append(unavailable, name)
			}
			continue
		}
		c.calls[name].ObserveTotal(metrix.SampleValue(counts.Calls))
	}
	// The set of attached hooks is fixed for the lifetime of the reader.
	if len(unavailable) > 0 {
		c.Warningf("requested synchronization probes unavailable on this kernel: %s", strings.Join(unavailable, ", "))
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
