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

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpretransmit"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var chartTemplate string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery               int  `yaml:"update_every,omitempty" json:"update_every"`
	CollectPIDs               bool `yaml:"collect_pids,omitempty" json:"collect_pids,omitempty"`
	CollectTCPOutcomes        bool `yaml:"collect_tcp_outcomes,omitempty" json:"collect_tcp_outcomes,omitempty"`
	CollectTCPRetransmissions bool `yaml:"collect_tcp_retransmissions,omitempty" json:"collect_tcp_retransmissions,omitempty"`
}

func Register(reg collectorapi.Registry, publisher *pidpublish.Service) {
	reg.Register("socket", collectorapi.Creator{
		Defaults: collectorapi.Defaults{
			UpdateEvery: defaultUpdateEvery,
			Disabled:    true,
		},
		InstancePolicy:    collectorapi.InstancePolicySingle,
		CreateV2:          func() collectorapi.CollectorV2 { return New(publisher) },
		Config:            func() any { return &Config{} },
		JobConfigSchema:   configSchema,
		InstanceFunctions: instanceFunctions,
		MethodHandler:     methodHandler,
	})
}

func New(publisher *pidpublish.Service) *Collector {
	return &Collector{
		Config: Config{
			UpdateEvery: defaultUpdateEvery,
		},
		store:               metrix.NewCollectorStore(),
		open:                native.Open,
		openOutcomes:        tcpoutcome.Open,
		openRetransmissions: tcpretransmit.Open,
		startPIDs:           func(interval int) (pidOutput, error) { return publisher.StartSocket(interval) },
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

	openRetransmissions  func() (tcpretransmit.Reader, error)
	retransmissions      tcpretransmit.Reader
	retransmissionView   retransmissionPublisher
	retransmissionWindow tcpretransmit.Window
	retransmitMetrics    retransmissionMetrics
	retransmissionRun    context.Context
	failRetransmissions  context.CancelCauseFunc

	store     metrix.CollectorStore
	templates *chartengine.TemplateSet
}

func (c *Collector) Configuration() any                         { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore         { return c.store }
func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	job := struct {
		Config       `yaml:",inline"`
		FunctionOnly any `yaml:"function_only"`
	}{Config: c.Config}
	if err := jobconfig.DecodeLocal(decode, "socket", &job); err != nil {
		return err
	}
	// Match the job manager, which enables function_only only for boolean true.
	if functionOnly, _ := job.FunctionOnly.(bool); functionOnly && job.CollectTCPRetransmissions {
		return errors.New("collect_tcp_retransmissions requires collection; remove function_only: true")
	}
	c.Config = job.Config
	return nil
}

func (c *Collector) Init(ctx context.Context) error {
	const maxSeconds = math.MaxUint32 // v6 shared-memory freshness interval
	if c.UpdateEvery <= 0 || uint64(c.UpdateEvery) > maxSeconds {
		return fmt.Errorf("update_every must be between 1 and %d seconds", maxSeconds)
	}
	var templates *chartengine.TemplateSet
	var err error
	if !c.CollectTCPOutcomes && !c.CollectTCPRetransmissions {
		templates, err = chartengine.NewTemplateSet(chartengine.TemplateSetSpec{})
	} else {
		templates, err = chartengine.NewTemplateSetYAML([]byte(chartTemplate))
	}
	if err != nil {
		return err
	}
	c.templates = templates
	if c.CollectTCPOutcomes {
		c.outcomeMetrics = newOutcomeMetrics(c.store.Write().SnapshotMeter(""))
	}
	if c.CollectTCPRetransmissions {
		c.retransmitMetrics = newRetransmissionMetrics(c.store.Write().SnapshotMeter(""))
	}
	return ctx.Err()
}

func (*Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.CollectPIDs && !c.CollectTCPOutcomes && !c.CollectTCPRetransmissions {
		return errors.New("enable at least one socket mode: collect_pids, collect_tcp_outcomes, collect_tcp_retransmissions")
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

	if err := c.attachChartReaders(ctx); err != nil {
		c.Cleanup(ctx)
		return err
	}
	// After readiness Cleanup owns the readers, since Collect may still be using them.
	defer c.outcomeView.Store(nil)
	defer c.retransmissionView.clear()
	if c.CollectTCPRetransmissions {
		c.retransmissionRun, c.failRetransmissions = context.WithCancelCause(ctx)
		ctx = c.retransmissionRun
		defer c.failRetransmissions(nil)
	}

	ready()
	if pids != nil {
		return c.runPIDs(ctx, reader, pids)
	}
	<-ctx.Done()
	return context.Cause(ctx)
}

func (c *Collector) attachChartReaders(ctx context.Context) error {
	if c.CollectTCPOutcomes {
		reader, err := c.openOutcomes()
		if err != nil {
			return fmt.Errorf("attach TCP outcome probes: %w", err)
		}
		c.outcomes = reader
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.CollectTCPRetransmissions {
		reader, err := c.openRetransmissions()
		if err != nil {
			return fmt.Errorf("attach TCP retransmission probes: %w", err)
		}
		c.retransmissions = reader
	}
	return ctx.Err()
}

func (c *Collector) Collect(ctx context.Context) error {
	if !c.CollectTCPOutcomes && !c.CollectTCPRetransmissions {
		return nil
	}
	// The runner may still be waiting for an in-flight PID read to finish.
	// Keep collection fenced after an uncertain retransmission bank switch.
	if c.retransmissionRun != nil {
		if cause := context.Cause(c.retransmissionRun); errors.Is(cause, tcpretransmit.ErrUnrecoverable) {
			return cause
		}
	}
	var outcomesErr, retransmissionsErr error
	if c.CollectTCPOutcomes && ctx.Err() == nil {
		outcomesErr = c.collectOutcomes(ctx)
	}
	if c.CollectTCPRetransmissions && ctx.Err() == nil {
		retransmissionsErr = c.collectRetransmissions(ctx)
	}
	if err := ctx.Err(); err != nil {
		c.outcomeView.Store(nil)
		c.retransmissionView.clear()
		return err
	}
	if errors.Is(retransmissionsErr, tcpretransmit.ErrUnrecoverable) {
		c.failRetransmissions(retransmissionsErr)
		return retransmissionsErr
	}
	if !c.CollectTCPRetransmissions {
		return outcomesErr
	}
	if !c.CollectTCPOutcomes {
		return retransmissionsErr
	}
	if outcomesErr != nil && retransmissionsErr != nil {
		return errors.Join(outcomesErr, retransmissionsErr)
	}
	if outcomesErr != nil {
		c.Limit("socket-tcp-outcomes", 1, time.Minute).Warningf("%v", outcomesErr)
	}
	if retransmissionsErr != nil {
		c.Limit("socket-tcp-retransmissions", 1, time.Minute).Warningf("%v", retransmissionsErr)
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	c.outcomeView.Store(nil)
	if c.outcomes != nil {
		c.outcomes.Close()
		c.outcomes = nil
	}
	c.retransmissionView.clear()
	c.retransmissionWindow = tcpretransmit.Window{}
	c.retransmissionRun = nil
	c.failRetransmissions = nil
	if c.retransmissions != nil {
		c.retransmissions.Close()
		c.retransmissions = nil
	}
}
