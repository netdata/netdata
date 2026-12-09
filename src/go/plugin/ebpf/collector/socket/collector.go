// SPDX-License-Identifier: GPL-3.0-or-later

// Package socket reports Linux TCP and UDP activity for the host and optionally for processes.
package socket

import (
	"context"
	_ "embed"
	"fmt"
	"math"
	"runtime"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/socketfunc"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/protocol"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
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
		FunctionOnly:    true,
		SharedFunctions: socketfunc.Methods,
		MethodHandler: func(job collectorapi.RuntimeJob) funcapi.MethodHandler {
			return socketfunc.New(job.Collector().(*Collector))
		},
	})
}

func New(publisher *pidpublish.Service) *Collector {
	return &Collector{
		Config: Config{
			UpdateEvery: defaultUpdateEvery,
		},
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

	mu     sync.RWMutex
	sample protocol.Sample
}

func (c *Collector) Configuration() any               { return c.Config }
func (*Collector) MetricStore() metrix.CollectorStore { return nil }
func (*Collector) Collect(context.Context) error      { return nil }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "socket", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error {
	maxSeconds := uint64(math.MaxInt64 / time.Second)
	if c.CollectPIDs {
		maxSeconds = math.MaxUint32 // v6 shared-memory freshness interval
	}
	if c.UpdateEvery <= 0 || uint64(c.UpdateEvery) > maxSeconds {
		return fmt.Errorf("update_every must be between 1 and %d seconds", maxSeconds)
	}
	return ctx.Err()
}

func (*Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// The development socket job is available on the two native socket targets.
	if !c.CollectPIDs && runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return fmt.Errorf("socket requires Linux amd64 or arm64 (built for %s/%s)", runtime.GOOS, runtime.GOARCH)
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

	protocols := protocol.NewSampler(pluginconfig.HostPrefix())
	ready()
	ticker := time.NewTicker(time.Duration(c.UpdateEvery) * time.Second)
	defer ticker.Stop()
	for {
		current := protocols.Sample()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.mu.Lock()
		c.sample = current
		c.mu.Unlock()

		if pids != nil {
			if err := reader.RefreshTargets(); err != nil {
				c.Limit("socket-attach", 1, time.Minute).Warningf("refresh socket PID probes: %v", err)
			}
			if err := pids.Collect(ctx); err != nil && ctx.Err() == nil {
				c.Limit("socket-pids", 1, time.Minute).Warningf("collect socket PID counters: %v", err)
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// LatestSample returns the last completed collection without polling procfs.
func (c *Collector) LatestSample() protocol.Sample {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sample
}

func (c *Collector) Cleanup(context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sample = protocol.Sample{}
}
