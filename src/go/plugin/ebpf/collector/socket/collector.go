// SPDX-License-Identifier: GPL-3.0-or-later

// Package socket collects socket activity on Linux.
package socket

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var outcomeChartTemplate string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery int  `yaml:"update_every,omitempty" json:"update_every"`
	CollectPIDs bool `yaml:"collect_pids,omitempty" json:"collect_pids,omitempty"`
}

func Register(reg collectorapi.Registry, publisher *pidpublish.Service) {
	reg.Register("socket", collectorapi.Creator{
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
	return &Collector{
		Config: Config{
			UpdateEvery: defaultUpdateEvery,
		},
		store:     metrix.NewCollectorStore(),
		open:      native.Open,
		startPIDs: func(interval int) (pidOutput, error) { return publisher.StartSocket(interval) },
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	open       func() (native.Reader, error)
	startPIDs  func(int) (pidOutput, error)
	pidSources pidtracker.Sources

	openOutcomes   func() (tcpoutcome.Reader, error)
	outcomes       tcpoutcome.Reader
	outcomeMetrics outcomeMetrics
	store          metrix.CollectorStore
	templates      *chartengine.TemplateSet
}

func (c *Collector) Configuration() any                         { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore         { return c.store }
func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "socket", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error {
	const maxSeconds = math.MaxUint32 // v6 shared-memory freshness interval
	if c.UpdateEvery <= 0 || uint64(c.UpdateEvery) > maxSeconds {
		return fmt.Errorf("update_every must be between 1 and %d seconds", maxSeconds)
	}
	var templates *chartengine.TemplateSet
	var err error
	if c.openOutcomes == nil {
		templates, err = chartengine.NewTemplateSet(chartengine.TemplateSetSpec{})
	} else {
		templates, err = chartengine.NewTemplateSetYAML([]byte(outcomeChartTemplate))
	}
	if err != nil {
		return err
	}
	c.templates = templates
	if c.openOutcomes != nil {
		c.outcomeMetrics = newOutcomeMetrics(c.store.Write().SnapshotMeter(""))
	}
	return ctx.Err()
}

func (*Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.CollectPIDs && c.openOutcomes == nil {
		return errors.New("set collect_pids: true to enable the socket job for per-process activity")
	}
	var reader native.Reader
	var pids pidtracker.Collection
	if c.CollectPIDs {
		var err error
		reader, err = c.open()
		if err != nil {
			return fmt.Errorf("attach socket PID probes: %w", err)
		}
		defer reader.Close()
		if err := ctx.Err(); err != nil {
			return err
		}
		pids, err = c.openPIDTracker(reader)
		if err != nil {
			return err
		}
		defer pids.Close()
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	if c.openOutcomes != nil {
		outcomes, err := c.openOutcomes()
		if err != nil {
			return fmt.Errorf("attach TCP outcome probes: %w", err)
		}
		if err := ctx.Err(); err != nil {
			outcomes.Close()
			return err
		}
		// Cleanup closes the reader after Run and in-flight collection exit.
		c.outcomes = outcomes
	}

	ready()
	if pids != nil {
		return c.runPIDs(ctx, reader, pids)
	}
	<-ctx.Done()
	return ctx.Err()
}

func (c *Collector) Collect(ctx context.Context) error {
	if c.openOutcomes == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.outcomes == nil {
		return errors.New("TCP outcome probes are not attached")
	}
	counts, err := c.outcomes.Snapshot()
	if err != nil {
		return fmt.Errorf("read TCP outcome counters: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.outcomeMetrics.observe(counts)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.outcomes != nil {
		c.outcomes.Close()
		c.outcomes = nil
	}
}
