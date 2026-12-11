// SPDX-License-Identifier: GPL-3.0-or-later

// Package socket collects socket activity on Linux.
package socket

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/failuresfunc"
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
	UpdateEvery        int  `yaml:"update_every,omitempty" json:"update_every"`
	CollectPIDs        bool `yaml:"collect_pids,omitempty" json:"collect_pids,omitempty"`
	CollectTCPOutcomes bool `yaml:"collect_tcp_outcomes,omitempty" json:"collect_tcp_outcomes,omitempty"`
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
		InstanceFunctions: func(job collectorapi.RuntimeJob) []funcapi.FunctionConfig {
			c, ok := job.Collector().(*Collector)
			if !ok || !c.CollectTCPOutcomes {
				return nil
			}
			return failuresfunc.Methods(c.UpdateEvery)
		},
		MethodHandler: func(job collectorapi.RuntimeJob) funcapi.MethodHandler {
			c, ok := job.Collector().(*Collector)
			if !ok {
				return nil
			}
			return failuresfunc.New(&c.outcomeView, c.UpdateEvery)
		},
	})
}

func New(publisher *pidpublish.Service) *Collector {
	return &Collector{
		Config: Config{
			UpdateEvery: defaultUpdateEvery,
		},
		store:        metrix.NewCollectorStore(),
		open:         native.Open,
		openOutcomes: tcpoutcome.Open,
		startPIDs:    func(interval int) (pidOutput, error) { return publisher.StartSocket(interval) },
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
	outcomeView    atomic.Pointer[tcpoutcome.View]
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
	if !c.CollectTCPOutcomes {
		templates, err = chartengine.NewTemplateSet(chartengine.TemplateSetSpec{})
	} else {
		templates, err = chartengine.NewTemplateSetYAML([]byte(outcomeChartTemplate))
	}
	if err != nil {
		return err
	}
	c.templates = templates
	if c.CollectTCPOutcomes {
		c.outcomeMetrics = newOutcomeMetrics(c.store.Write().SnapshotMeter(""))
	}
	return ctx.Err()
}

func (*Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.CollectPIDs && !c.CollectTCPOutcomes {
		return errors.New("set collect_pids: true or collect_tcp_outcomes: true to enable the socket job")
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

	if c.CollectTCPOutcomes {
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
		defer c.outcomeView.Store(nil)
	}

	ready()
	if pids != nil {
		return c.runPIDs(ctx, reader, pids)
	}
	<-ctx.Done()
	return ctx.Err()
}

func (c *Collector) Collect(ctx context.Context) error {
	if !c.CollectTCPOutcomes {
		return nil
	}
	if err := ctx.Err(); err != nil {
		c.outcomeView.Store(nil)
		return err
	}
	if c.outcomes == nil {
		return errors.New("TCP outcome probes are not attached")
	}
	counts, err := c.outcomes.Snapshot()
	if err != nil {
		c.outcomeView.Store(nil)
		return fmt.Errorf("read TCP outcome counters: %w", err)
	}
	view, detailErr := c.outcomes.Recent()
	if err := ctx.Err(); err != nil {
		c.outcomeView.Store(nil)
		return err
	}
	c.outcomeMetrics.observe(counts)
	if detailErr != nil || view == nil {
		c.outcomeView.Store(nil)
		if detailErr != nil {
			c.Limit("socket-tcp-failures", 1, time.Minute).Warningf("collect recent TCP failures: %v", detailErr)
		}
		return nil
	}
	sample := *view
	// Permit a one-second scheduler tick for the next poll. Retention can
	// expire sooner when the sample is close to a rotation boundary.
	if until := sample.Through.Add((time.Duration(c.UpdateEvery) + 1) * time.Second); until.Before(sample.Expires) {
		sample.Expires = until
	}
	c.outcomeView.Store(&sample)
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	c.outcomeView.Store(nil)
	if c.outcomes != nil {
		c.outcomes.Close()
		c.outcomes = nil
	}
}
