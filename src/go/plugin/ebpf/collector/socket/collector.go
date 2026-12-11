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
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpaccept"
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
	CollectTCPAcceptOverflows bool `yaml:"collect_tcp_accept_overflows,omitempty" json:"collect_tcp_accept_overflows,omitempty"`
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
		openAcceptOverflows: tcpaccept.Open,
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
	retransmissionView   intervalPublisher[tcpretransmit.View]
	retransmissionWindow tcpretransmit.Window
	retransmitMetrics    retransmissionMetrics

	openAcceptOverflows   func() (tcpaccept.Reader, error)
	acceptOverflows       tcpaccept.Reader
	acceptOverflowView    intervalPublisher[tcpaccept.View]
	acceptOverflowWindow  tcpaccept.Window
	acceptOverflowMetrics acceptOverflowMetrics

	chartRun         context.Context
	failChartReaders context.CancelCauseFunc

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
	if functionOnly, _ := job.FunctionOnly.(bool); functionOnly {
		switch {
		case job.CollectTCPRetransmissions:
			return errors.New("collect_tcp_retransmissions requires collection; remove function_only: true")
		case job.CollectTCPAcceptOverflows:
			return errors.New("collect_tcp_accept_overflows requires collection; remove function_only: true")
		}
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
	if !c.chartModesEnabled() {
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
	if c.CollectTCPAcceptOverflows {
		c.acceptOverflowMetrics = newAcceptOverflowMetrics(c.store.Write().SnapshotMeter(""))
	}
	return ctx.Err()
}

func (*Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.CollectPIDs && !c.chartModesEnabled() {
		return errors.New("enable at least one socket mode: collect_pids, collect_tcp_outcomes, collect_tcp_retransmissions, collect_tcp_accept_overflows")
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
	defer c.clearViews()
	if c.CollectTCPRetransmissions || c.CollectTCPAcceptOverflows {
		c.chartRun, c.failChartReaders = context.WithCancelCause(ctx)
		ctx = c.chartRun
		defer c.failChartReaders(nil)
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
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.CollectTCPAcceptOverflows {
		reader, err := c.openAcceptOverflows()
		if err != nil {
			return fmt.Errorf("attach TCP accept overflow probes: %w", err)
		}
		c.acceptOverflows = reader
	}
	return ctx.Err()
}

func (c *Collector) chartModesEnabled() bool {
	return c.CollectTCPOutcomes || c.CollectTCPRetransmissions || c.CollectTCPAcceptOverflows
}

func (c *Collector) Collect(ctx context.Context) error {
	if !c.chartModesEnabled() {
		return nil
	}
	// The runner may still be waiting for an in-flight PID read to finish.
	// Keep collection fenced after an uncertain detail bank switch.
	if c.chartRun != nil {
		if cause := context.Cause(c.chartRun); unrecoverableChartRead(cause) {
			return cause
		}
	}

	modes := [...]struct {
		enabled bool
		logKey  string
		collect func(context.Context) error
		err     error
	}{
		{enabled: c.CollectTCPOutcomes, logKey: "socket-tcp-outcomes", collect: c.collectOutcomes},
		{enabled: c.CollectTCPRetransmissions, logKey: "socket-tcp-retransmissions", collect: c.collectRetransmissions},
		{enabled: c.CollectTCPAcceptOverflows, logKey: "socket-tcp-accept-overflows", collect: c.collectAcceptOverflows},
	}
	var succeeded bool
	var errs []error
	for i := range modes {
		mode := &modes[i]
		if !mode.enabled || ctx.Err() != nil {
			continue
		}
		mode.err = mode.collect(ctx)
		if unrecoverableChartRead(mode.err) {
			c.failChartReaders(mode.err)
			c.clearViews()
			return mode.err
		}
		if mode.err == nil {
			succeeded = true
		} else {
			errs = append(errs, mode.err)
		}
	}

	if err := ctx.Err(); err != nil {
		c.clearViews()
		return err
	}
	if !succeeded {
		if len(errs) == 1 {
			return errs[0]
		}
		return errors.Join(errs...)
	}
	for _, mode := range modes {
		if mode.err != nil {
			c.Limit(mode.logKey, 1, time.Minute).Warningf("%v", mode.err)
		}
	}
	return nil
}

func unrecoverableChartRead(err error) bool {
	return errors.Is(err, tcpretransmit.ErrUnrecoverable) || errors.Is(err, tcpaccept.ErrUnrecoverable)
}

func (c *Collector) clearViews() {
	c.outcomeView.Store(nil)
	c.retransmissionView.clear()
	c.acceptOverflowView.clear()
}

func (c *Collector) Cleanup(context.Context) {
	c.clearViews()
	c.chartRun = nil
	c.failChartReaders = nil
	c.retransmissionWindow = tcpretransmit.Window{}
	c.acceptOverflowWindow = tcpaccept.Window{}
	if c.outcomes != nil {
		c.outcomes.Close()
		c.outcomes = nil
	}
	if c.retransmissions != nil {
		c.retransmissions.Close()
		c.retransmissions = nil
	}
	if c.acceptOverflows != nil {
		c.acceptOverflows.Close()
		c.acceptOverflows = nil
	}
}
