// SPDX-License-Identifier: GPL-3.0-or-later

// Package fd reports host-wide and optional per-process Linux file descriptor calls and errors.
package fd

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/fd"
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
	UpdateEvery  int  `yaml:"update_every,omitempty" json:"update_every"`
	CollectPIDs  bool `yaml:"collect_pids,omitempty" json:"collect_pids,omitempty"`
	ReportErrors bool `yaml:"report_errors,omitempty" json:"report_errors,omitempty"`
}

func Register(reg collectorapi.Registry, publisher *pidpublish.Service) {
	reg.Register("fd", collectorapi.Creator{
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
	meter := store.Write().SnapshotMeter("")
	return &Collector{
		Config:      Config{UpdateEvery: defaultUpdateEvery},
		store:       store,
		openCalls:   meter.Counter("file_descriptor_open_calls"),
		closeCalls:  meter.Counter("file_descriptor_close_calls"),
		openErrors:  meter.Counter("file_descriptor_open_errors"),
		closeErrors: meter.Counter("file_descriptor_close_errors"),
		open:        native.Open,
		startPIDs: func(updateEvery int, reportErrors bool) (pidOutput, error) {
			return publisher.StartFD(updateEvery, reportErrors)
		},
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store       metrix.CollectorStore
	openCalls   metrix.SnapshotCounter
	closeCalls  metrix.SnapshotCounter
	openErrors  metrix.SnapshotCounter
	closeErrors metrix.SnapshotCounter

	open       func(bool) (native.Reader, error)
	startPIDs  func(int, bool) (pidOutput, error)
	pidSources pidtracker.Sources
	pids       pidtracker.Collection
	reader     native.Reader
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "fd", &c.Config)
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
		return fmt.Errorf("attach file descriptor probes: %w", err)
	}
	if err := ctx.Err(); err != nil {
		reader.Close()
		return err
	}

	var runPIDs func(context.Context) error
	if c.CollectPIDs {
		events, _ := reader.(native.PIDReader)
		counts, _ := reader.(native.PIDMapReader)
		if events == nil && counts == nil {
			reader.Close()
			return errors.New("file descriptor reader does not support PID collection")
		}
		output, err := c.startPIDs(c.UpdateEvery, c.ReportErrors)
		if err != nil {
			reader.Close()
			return fmt.Errorf("start file descriptor PID publication: %w", err)
		}
		if err := ctx.Err(); err != nil {
			output.Close()
			reader.Close()
			return err
		}
		if events != nil {
			tracker := newPIDTracker(output, c.pidSources, c.ReportErrors)
			c.pids = tracker
			runPIDs = func(ctx context.Context) error { return events.RunPIDs(ctx, tracker.Consume) }
		} else {
			c.pids = newPIDMapTracker(counts, output, c.pidSources, c.ReportErrors)
		}
	}

	// Readiness hands the reader to Collect. Cleanup closes it after the
	// managed runner and any in-flight collection have exited.
	c.reader = reader
	ready()
	if runPIDs != nil {
		err := runPIDs(ctx)
		if ctx.Err() == nil {
			c.pids.Close()
			if err == nil {
				err = errors.New("PID event reader stopped")
			}
			c.Warningf("collect file descriptor PID events: %v", err)
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

func (c *Collector) Collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.reader == nil {
		return errors.New("file descriptor probes are not attached")
	}
	snapshot, readErr := c.reader.Read()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.pids != nil {
		pidErr := c.pids.Collect(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		if pidErr != nil {
			c.Limit("fd-pids", 1, time.Minute).Warningf("collect file descriptor PID data: %v", pidErr)
		}
	}
	if readErr != nil {
		return fmt.Errorf("read file descriptor counters: %w", readErr)
	}

	c.openCalls.ObserveTotal(metrix.SampleValue(snapshot.Open))
	c.closeCalls.ObserveTotal(metrix.SampleValue(snapshot.Close))
	if c.ReportErrors {
		c.openErrors.ObserveTotal(metrix.SampleValue(snapshot.OpenErrors))
		c.closeErrors.ObserveTotal(metrix.SampleValue(snapshot.CloseErrors))
	}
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
