// SPDX-License-Identifier: GPL-3.0-or-later

// Package filesystem reports the duration of Linux filesystem method calls.
package filesystem

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	probe "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/filesystem"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/latency"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed charts.yaml
var charts string

//go:embed config_schema.json
var configSchema string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery int      `yaml:"update_every,omitempty" json:"update_every"`
	Filesystems []string `yaml:"filesystems" json:"filesystems"`
}

func Register(reg collectorapi.Registry) {
	reg.Register("filesystem", collectorapi.Creator{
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

	path   string
	open   func() (probe.Reader, error)
	reader probe.Reader
	links  map[string]attachment
	store  metrix.CollectorStore
	meter  metrix.SnapshotMeter
	hist   map[string]metrix.SnapshotHistogram
}

type attachment struct {
	link       probe.Link
	retryAfter time.Time
}

func newCollector() *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	c := &Collector{
		Config: Config{UpdateEvery: defaultUpdateEvery},
		path:   "/proc/self/mountinfo",
		open:   probe.Open,
		links:  make(map[string]attachment),
		store:  store,
		meter:  meter,
		hist:   make(map[string]metrix.SnapshotHistogram),
	}
	for _, d := range drivers {
		c.Filesystems = append(c.Filesystems, d.name)
	}
	for _, name := range []string{"read", "write", "open", "sync", "getattr"} {
		c.hist[name] = meter.Histogram(name + "_latency_microseconds")
	}
	return c
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return charts }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "filesystem", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error {
	if len(c.Filesystems) == 0 {
		return errors.New("filesystems must contain at least one filesystem type")
	}
	seen := make(map[string]bool)
	for i, name := range c.Filesystems {
		if !knownFilesystem(name) {
			return fmt.Errorf("unsupported filesystem at filesystems[%d]. Choose from ext4, xfs, btrfs, nfs and zfs", i)
		}
		if seen[name] {
			return fmt.Errorf("duplicate filesystem %q", name)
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
	reader, err := c.open()
	if err != nil {
		return fmt.Errorf("initialize filesystem latency probes: %w", err)
	}
	c.reader = reader
	if err := c.sample(ctx, false); err != nil {
		return err
	}
	ready()
	<-ctx.Done()
	return ctx.Err()
}

func (c *Collector) Collect(ctx context.Context) error { return c.sample(ctx, true) }

func (c *Collector) sample(ctx context.Context, publish bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.reader == nil {
		return errors.New("filesystem latency reader is not initialized")
	}
	mounted, err := mountedTypes(c.path)
	if err != nil {
		return fmt.Errorf("discover mounted filesystem types: %w", err)
	}
	targets := mountedTargets(c.Filesystems, mounted)
	wanted := make(map[string]bool)
	for _, t := range targets {
		for _, symbol := range t.symbols {
			wanted[symbol] = true
		}
	}
	for symbol := range c.links {
		if !wanted[symbol] {
			c.forget(symbol)
		}
	}
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		available := false
		for _, symbol := range t.symbols {
			attached, err := c.attach(symbol, t)
			if err != nil {
				return err
			}
			available = available || attached
		}
		if !available {
			continue
		}
		s, err := c.reader.Read(t.slot)
		if err != nil {
			return fmt.Errorf("read %s %s latency: %w", t.filesystem, t.operation, err)
		}
		if !publish {
			continue
		}
		labels := c.meter.LabelSet(metrix.Label{Key: "filesystem", Value: t.filesystem})
		c.hist[t.operation].ObservePoint(latency.Point(s.Buckets, s.SumNanoseconds), labels)
	}
	return ctx.Err()
}

func (c *Collector) attach(symbol string, t target) (bool, error) {
	state, known := c.links[symbol]
	if state.link != nil {
		return true, nil
	}
	now := time.Now()
	if now.Before(state.retryAfter) {
		return false, nil
	}
	link, err := c.reader.Attach(symbol, t.slot)
	if errors.Is(err, probe.ErrUnavailable) {
		if !known {
			c.Warningf("cannot measure %s %s: %v", t.filesystem, t.operation, err)
		}
		c.links[symbol] = attachment{retryAfter: now.Add(time.Minute)}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("attach %s: %w", symbol, err)
	}
	c.links[symbol] = attachment{link: link}
	return true, nil
}

func (c *Collector) forget(symbol string) {
	if link := c.links[symbol].link; link != nil {
		link.Close()
	}
	delete(c.links, symbol)
}

func (c *Collector) Cleanup(context.Context) {
	for symbol := range c.links {
		c.forget(symbol)
	}
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
}
