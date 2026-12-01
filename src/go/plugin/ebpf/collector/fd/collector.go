// SPDX-License-Identifier: GPL-3.0-or-later

// Package fd reports host-wide Linux file descriptor calls and errors.
package fd

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/fd"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed charts.yaml
var chartTemplate string

//go:embed config_schema.json
var configSchema string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery  int  `yaml:"update_every,omitempty" json:"update_every"`
	ReportErrors bool `yaml:"report_errors,omitempty" json:"report_errors,omitempty"`
}

func Register(reg collectorapi.Registry) {
	reg.Register("fd", collectorapi.Creator{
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
		Config:      Config{UpdateEvery: defaultUpdateEvery},
		store:       store,
		openCalls:   meter.Counter("file_descriptor_open_calls"),
		closeCalls:  meter.Counter("file_descriptor_close_calls"),
		openErrors:  meter.Counter("file_descriptor_open_errors"),
		closeErrors: meter.Counter("file_descriptor_close_errors"),
		open:        native.Open,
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

	open   func() (native.Reader, error)
	reader native.Reader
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
	reader, err := c.open()
	if err != nil {
		return fmt.Errorf("attach file descriptor probes: %w", err)
	}
	if err := ctx.Err(); err != nil {
		reader.Close()
		return err
	}

	// Readiness hands the reader to Collect. Cleanup closes it after any
	// in-flight native read has returned.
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
		return errors.New("file descriptor probes are not attached")
	}
	snapshot, readErr := c.reader.Read()
	if err := ctx.Err(); err != nil {
		return err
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
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
}
