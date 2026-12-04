// SPDX-License-Identifier: GPL-3.0-or-later

// Package vfs reports completed Linux VFS calls and transferred bytes.
package vfs

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/vfs"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed charts.yaml
var chartTemplate string

//go:embed config_schema.json
var configSchema string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery  int  `yaml:"update_every,omitempty"  json:"update_every"`
	CollectPIDs  bool `yaml:"collect_pids,omitempty"  json:"collect_pids,omitempty"`
	ReportErrors bool `yaml:"report_errors,omitempty" json:"report_errors,omitempty"`
}

func Register(reg collectorapi.Registry, classifiers *workload.Service) {
	reg.Register("vfs", collectorapi.Creator{
		Defaults: collectorapi.Defaults{
			UpdateEvery: defaultUpdateEvery,
			Disabled:    true,
		},
		InstancePolicy:  collectorapi.InstancePolicySingle,
		CreateV2:        func() collectorapi.CollectorV2 { return New(classifiers) },
		Config:          func() any { return &Config{} },
		JobConfigSchema: configSchema,
	})
}

type counters struct {
	calls, errors         [native.OperationCount]metrix.SnapshotCounter
	readBytes, writeBytes metrix.SnapshotCounter
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store          metrix.CollectorStore
	meter          metrix.SnapshotMeter
	host           counters
	scopes         [3]counters
	classifiers    *workload.Service
	scoped         *workload.Subscription
	open           func() (native.Reader, error)
	openScoped     func() (native.ScopedReader, error)
	reader         native.Reader
	fsyncAvailable bool
}

func newCounters(meter metrix.SnapshotMeter, prefix string) counters {
	m := counters{
		readBytes:  meter.Counter(prefix + "read_bytes"),
		writeBytes: meter.Counter(prefix + "write_bytes"),
	}
	for i, op := range [native.OperationCount]string{
		native.Read:     "read",
		native.Write:    "write",
		native.OpenFile: "open",
		native.Create:   "create",
		native.Unlink:   "unlink",
		native.Fsync:    "fsync",
	} {
		m.calls[i] = meter.Counter(prefix + op + "_calls")
		m.errors[i] = meter.Counter(prefix + op + "_errors")
	}
	return m
}

func New(classifiers *workload.Service) *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	return &Collector{
		Config: Config{
			UpdateEvery: defaultUpdateEvery,
		},
		store: store,
		meter: meter,
		host:  newCounters(meter, "vfs_"),
		scopes: [...]counters{
			workload.Application:  newCounters(meter, "app_vfs_"),
			workload.Cgroup:       newCounters(meter, "cgroup_vfs_"),
			workload.ServiceScope: newCounters(meter, "service_vfs_"),
		},
		classifiers: classifiers,
		open:        native.Open,
		openScoped:  native.OpenScoped,
	}
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "vfs", &c.Config)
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
			return fmt.Errorf("attach scoped VFS probes: %w", err)
		}
		sub, err := c.classifiers.Subscribe(ctx, reader, c.Warningf, "vfs")
		if err != nil {
			reader.Close()
			return fmt.Errorf("start VFS classification: %w", err)
		}
		c.scoped = sub
		c.useReader(reader)
		ready()
		return sub.Run()
	}

	reader, err := c.open()
	if err != nil {
		return fmt.Errorf("attach VFS probes: %w", err)
	}
	if err := ctx.Err(); err != nil {
		reader.Close()
		return err
	}
	c.useReader(reader)
	ready()
	<-ctx.Done()
	return ctx.Err()
}

func (c *Collector) useReader(reader native.Reader) {
	fsyncErr := reader.FsyncError()
	c.fsyncAvailable = fsyncErr == nil
	if fsyncErr != nil {
		c.Warningf("omitting VFS fsync dimensions: %v", fsyncErr)
	}
	c.reader = reader
}

func (c *Collector) Collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.reader == nil {
		return errors.New("VFS probes are not attached")
	}
	if c.scoped != nil {
		return c.scoped.Collect(func() error { return c.collectHost(ctx) }, c.observeScope)
	}
	return c.collectHost(ctx)
}

func (c *Collector) collectHost(ctx context.Context) error {
	sample, err := c.reader.Read()
	if err != nil {
		return fmt.Errorf("read VFS counters: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.observe(&c.host, sample)
	return nil
}

func (c *Collector) observeScope(s workload.Series) {
	sample := native.Snapshot{
		ReadBytes:  s.Total(process.VFSReadBytes),
		WriteBytes: s.Total(process.VFSWriteBytes),
	}
	for i := range sample.Calls {
		sample.Calls[i] = s.Total(process.VFSRead + process.EventKind(i))
		if c.ReportErrors {
			sample.Errors[i] = s.Total(process.VFSReadError + process.EventKind(i))
		}
	}
	c.observe(&c.scopes[s.Class], sample, c.meter.LabelSet(s.Labels...))
}

func (c *Collector) observe(m *counters, sample native.Snapshot, labels ...metrix.LabelSet) {
	for i, calls := range sample.Calls {
		if i == int(native.Fsync) && !c.fsyncAvailable {
			continue
		}
		m.calls[i].ObserveTotal(metrix.SampleValue(calls), labels...)
		if c.ReportErrors {
			m.errors[i].ObserveTotal(metrix.SampleValue(sample.Errors[i]), labels...)
		}
	}
	m.readBytes.ObserveTotal(metrix.SampleValue(sample.ReadBytes), labels...)
	m.writeBytes.ObserveTotal(metrix.SampleValue(sample.WriteBytes), labels...)
}

func (c *Collector) Cleanup(context.Context) {
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
		c.scoped = nil
	}
}
