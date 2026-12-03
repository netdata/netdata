// SPDX-License-Identifier: GPL-3.0-or-later

// Package cachestat reports host-wide Linux page-cache activity.
package cachestat

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachestat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed charts.yaml
var chartTemplate string

//go:embed config_schema.json
var configSchema string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery int  `yaml:"update_every,omitempty" json:"update_every"`
	CollectPIDs bool `yaml:"collect_pids,omitempty" json:"collect_pids,omitempty"`
}

func Register(reg collectorapi.Registry, publisher *pidpublish.Service) {
	reg.Register("cachestat", collectorapi.Creator{
		Defaults: collectorapi.Defaults{
			UpdateEvery: defaultUpdateEvery,
			Disabled:    true,
		},
		InstancePolicy:  collectorapi.InstancePolicySingle,
		CreateV2:        func() collectorapi.CollectorV2 { return New(publisher) },
		Config:          func() any { return &Config{} },
		JobConfigSchema: configSchema,
	})
}

func New(publisher *pidpublish.Service) *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config:  Config{UpdateEvery: defaultUpdateEvery},
		store:   store,
		metrics: newCollectorMetrics(store.Write().SnapshotMeter("")),
		open:    native.Open,
		startPIDs: func(updateEvery int) (pidOutput, error) {
			return publisher.StartCachestat(updateEvery)
		},
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics collectorMetrics

	open       func(bool) (native.Reader, error)
	startPIDs  func(int) (pidOutput, error)
	pidSources pidtracker.Sources
	pids       pidtracker.Collection
	reader     native.Reader
	state      cacheActivity
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "cachestat", &c.Config)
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
	reader, err := c.open(c.CollectPIDs)
	if err != nil {
		return fmt.Errorf("attach page cache probes: %w", err)
	}
	if err := ctx.Err(); err != nil {
		reader.Close()
		return err
	}

	if c.CollectPIDs {
		processes, _ := reader.(native.PIDMapReader)
		threads, _ := reader.(native.ThreadReader)
		if processes == nil && threads == nil {
			reader.Close()
			return errors.New("page cache reader does not support PID collection")
		}
		output, err := c.startPIDs(c.UpdateEvery)
		if err != nil {
			reader.Close()
			return err
		}
		if err := ctx.Err(); err != nil {
			output.Close()
			reader.Close()
			return err
		}
		if processes != nil {
			c.pids = pidtracker.NewMap(processes, output, c.pidSources, cachestatMapRow, pidtracker.AllMapRows)
		} else {
			tracker := newPIDTracker()
			tracker.reader = threads
			tracker.output = output
			c.pids = tracker
		}
	}

	// Readiness hands the reader to Collect. Cleanup closes it after both the
	// managed runner and any in-flight collection have exited.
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
		return errors.New("page cache probes are not attached")
	}
	current, globalErr := c.reader.Read()
	if err := ctx.Err(); err != nil {
		return err
	}

	if c.pids != nil {
		pidErr := c.pids.Collect(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		if pidErr != nil {
			c.Logger.Limit("cachestat-pids", 1, time.Minute).Warningf("collect page cache PID data: %v", pidErr)
		}
	}
	if globalErr != nil {
		return fmt.Errorf("read page cache counters: %w", globalErr)
	}
	c.metrics.observe(c.state.update(current))
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.pids != nil {
		c.pids.Close()
		c.pids = nil
	}
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
}
