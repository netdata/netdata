// SPDX-License-Identifier: GPL-3.0-or-later

// Package socket reports per-process TCP and UDP activity on Linux.
package socket

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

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

	store     metrix.CollectorStore
	templates *chartengine.TemplateSet
}

func (c *Collector) Configuration() any                         { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore         { return c.store }
func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }
func (*Collector) Collect(context.Context) error                { return nil }
func (*Collector) Cleanup(context.Context)                      {}

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "socket", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error {
	const maxSeconds = math.MaxUint32 // v6 shared-memory freshness interval
	if c.UpdateEvery <= 0 || uint64(c.UpdateEvery) > maxSeconds {
		return fmt.Errorf("update_every must be between 1 and %d seconds", maxSeconds)
	}
	// The job publishes shared-memory PID rows. It owns no charts.
	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{})
	if err != nil {
		return err
	}
	c.templates = templates
	return ctx.Err()
}

func (*Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.CollectPIDs {
		return errors.New("set collect_pids: true to enable the socket job for per-process activity")
	}
	reader, err := c.open()
	if err != nil {
		return fmt.Errorf("attach socket PID probes: %w", err)
	}
	defer reader.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	pids, err := c.openPIDTracker(reader)
	if err != nil {
		return err
	}
	defer pids.Close()
	if err := ctx.Err(); err != nil {
		return err
	}

	ready()
	ticker := time.NewTicker(time.Duration(c.UpdateEvery) * time.Second)
	defer ticker.Stop()
	for {
		if err := reader.RefreshTargets(); err != nil {
			c.Limit("socket-attach", 1, time.Minute).Warningf("refresh socket PID probes: %v", err)
		}
		if err := pids.Collect(ctx); err != nil && ctx.Err() == nil {
			c.Limit("socket-pids", 1, time.Minute).Warningf("collect socket PID counters: %v", err)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
