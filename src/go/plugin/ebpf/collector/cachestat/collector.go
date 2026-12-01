// SPDX-License-Identifier: GPL-3.0-or-later

// Package cachestat reports host-wide Linux page-cache activity.
package cachestat

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachestat"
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
	reg.Register("cachestat", collectorapi.Creator{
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
	return &Collector{
		Config:  Config{UpdateEvery: defaultUpdateEvery},
		store:   store,
		metrics: newCollectorMetrics(store.Write().SnapshotMeter("")),
		open:    native.Open,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics collectorMetrics

	open   func() (native.Reader, error)
	reader native.Reader
	state  cacheActivity
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }

// The framework accepts vnode on any job. Reject it during decoding so even
// a disabled job cannot persist a remote binding for local kernel samples.
func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	job := struct {
		Config `yaml:",inline"`
		Vnode  string `yaml:"vnode"`
	}{Config: c.Config}
	if err := decode(&job); err != nil {
		return err
	}
	if job.Vnode != "" {
		return errors.New("cachestat collects only from the local host. Remove vnode from the job configuration")
	}
	c.Config = job.Config
	return nil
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
		return fmt.Errorf("attach page cache probes: %w", err)
	}
	if err := ctx.Err(); err != nil {
		reader.Close()
		return err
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
	current, err := c.reader.Read()
	if err != nil {
		return fmt.Errorf("read page cache counters: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	c.metrics.observe(c.state.update(current))
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
}
