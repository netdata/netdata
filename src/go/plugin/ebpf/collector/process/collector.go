// SPDX-License-Identifier: GPL-3.0-or-later

// Package process reports Linux task lifecycle events.
package process

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed charts.yaml
var chartTemplate string

//go:embed config_schema.json
var configSchema string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery  int  `yaml:"update_every,omitempty" json:"update_every"`
	CollectPIDs  bool `yaml:"collect_pids,omitempty" json:"collect_pids"`
	ReportErrors bool `yaml:"report_errors,omitempty" json:"report_errors"`
}

func Register(reg collectorapi.Registry) {
	reg.Register("process", collectorapi.Creator{
		Defaults:        collectorapi.Defaults{UpdateEvery: defaultUpdateEvery, Disabled: true},
		InstancePolicy:  collectorapi.InstancePolicySingle,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		JobConfigSchema: configSchema,
	})
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store         metrix.CollectorStore
	meter         metrix.SnapshotMeter
	scopedMetrics [3][5]metrix.SnapshotCounter
	scoped        *scopedRuntime
	openScoped    func(bool) (native.ScopedReader, error)
	openFeed      func(context.Context, func(string, ...any)) (*scopeFeed, error)
	processes     metrix.SnapshotCounter
	threads       metrix.SnapshotCounter
	exited        metrix.SnapshotCounter
	released      metrix.SnapshotCounter
	failed        metrix.SnapshotCounter

	open   func(bool) (native.Reader, error)
	reader native.Reader
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	c := &Collector{
		Config:     Config{UpdateEvery: defaultUpdateEvery},
		store:      store,
		meter:      meter,
		openScoped: native.OpenScoped,
		openFeed:   openScopeFeed,
		processes:  meter.Counter("process_starts"),
		threads:    meter.Counter("thread_starts"),
		exited:     meter.Counter("task_exits"),
		released:   meter.Counter("task_releases"),
		failed:     meter.Counter("failed_task_creations"),
		open:       native.Open,
	}
	for i, scope := range scopeNames {
		for j, name := range eventNames {
			c.scopedMetrics[i][j] = meter.Counter(scope + "_" + name)
		}
	}
	return c
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "process", &c.Config)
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
		reader, err := c.openScoped(c.ReportErrors)
		if err != nil {
			return fmt.Errorf("attach scoped process probes: %w", err)
		}
		feed, err := c.openFeed(ctx, c.Warningf)
		if err != nil {
			reader.Close()
			return fmt.Errorf("start process classification feed: %w", err)
		}
		c.reader = reader
		c.scoped = &scopedRuntime{reader: reader, feed: feed, counts: newScopedCounts(), warn: c.Warningf}
		ready()
		return c.scoped.run(ctx)
	}
	reader, err := c.open(c.ReportErrors)
	if err != nil {
		return fmt.Errorf("attach process probes: %w", err)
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
		return errors.New("process probes are not attached")
	}
	if c.scoped != nil {
		c.scoped.mu.Lock()
		defer c.scoped.mu.Unlock()
	}
	snapshot, err := c.reader.Read()
	if err != nil {
		return fmt.Errorf("read process counters: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.scoped != nil {
		c.observeScopes()
	}
	c.processes.ObserveTotal(metrix.SampleValue(snapshot.Processes))
	c.threads.ObserveTotal(metrix.SampleValue(snapshot.Threads))
	c.exited.ObserveTotal(metrix.SampleValue(snapshot.Exited))
	c.released.ObserveTotal(metrix.SampleValue(snapshot.Released))
	if c.ReportErrors {
		c.failed.ObserveTotal(metrix.SampleValue(snapshot.Failed))
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
		c.scoped = nil
	}
}
