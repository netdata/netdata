// SPDX-License-Identifier: GPL-3.0-or-later

// Package socket reports Linux TCP and UDP activity for the host and optionally for processes.
package socket

import (
	"context"
	_ "embed"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/socketfunc"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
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

	open       func(bool) (native.Reader, error)
	startPIDs  func(int) (pidOutput, error)
	pidSources pidtracker.Sources

	mu           sync.RWMutex
	sample       native.Snapshot
	sampleWindow time.Duration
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
	reader, err := c.open(c.CollectPIDs)
	if err != nil {
		return fmt.Errorf("attach socket probes: %w", err)
	}
	defer reader.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	var pids pidtracker.Collection
	if c.CollectPIDs {
		pids, err = c.openPIDTracker(reader)
		if err != nil {
			return err
		}
		defer pids.Close()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	ready()
	return c.sampleLoop(ctx, reader, pids)
}

func (c *Collector) sampleLoop(ctx context.Context, reader native.Reader, pids pidtracker.Collection) error {
	// Function-only jobs skip Collect. The runner owns both the probes and
	// the sampling cadence, independently of requests for the latest sample.
	var prev native.Snapshot
	var lastRead time.Time
	sampleHost := func() {
		if ctx.Err() != nil {
			return
		}
		if err := reader.RefreshTargets(); err != nil {
			c.Limit("socket-attach", 1, time.Minute).Warningf("refresh socket probes: %v", err)
		}
		current, err := reader.Read()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			c.mu.Lock()
			c.sampleWindow = 0
			c.mu.Unlock()
			c.Limit("socket-read", 1, time.Minute).Warningf("read socket counters: %v", err)
			return
		}
		now := time.Now()
		var delta native.Snapshot
		window := time.Duration(c.UpdateEvery) * time.Second
		if !lastRead.IsZero() {
			delta = snapshotDelta(current, prev)
			window = now.Sub(lastRead)
		}
		prev, lastRead = current, now

		c.mu.Lock()
		c.sample, c.sampleWindow = delta, window
		c.mu.Unlock()
	}

	sample := func() {
		sampleHost()
		if pids != nil && ctx.Err() == nil {
			if err := pids.Collect(ctx); err != nil && ctx.Err() == nil {
				c.Limit("socket-pids", 1, time.Minute).Warningf("collect socket PID counters: %v", err)
			}
		}
	}
	sample()
	ticker := time.NewTicker(time.Duration(c.UpdateEvery) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			sample()
		}
	}
}

func (c *Collector) LatestSample() (native.Snapshot, time.Duration) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sample, c.sampleWindow
}

func (c *Collector) Cleanup(context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sample, c.sampleWindow = native.Snapshot{}, 0
}

func snapshotDelta(current, previous native.Snapshot) native.Snapshot {
	return native.Snapshot{
		TCPReceived:    counterDelta(current.TCPReceived, previous.TCPReceived),
		TCPSent:        counterDelta(current.TCPSent, previous.TCPSent),
		TCPErrors:      counterDelta(current.TCPErrors, previous.TCPErrors),
		TCPClose:       counterDelta(current.TCPClose, previous.TCPClose),
		TCPRetransmits: counterDelta(current.TCPRetransmits, previous.TCPRetransmits),
		TCPConnectIPv4: counterDelta(current.TCPConnectIPv4, previous.TCPConnectIPv4),
		TCPConnectIPv6: counterDelta(current.TCPConnectIPv6, previous.TCPConnectIPv6),
		TCPAccepted:    counterDelta(current.TCPAccepted, previous.TCPAccepted),
		UDPReceived:    counterDelta(current.UDPReceived, previous.UDPReceived),
		UDPSent:        counterDelta(current.UDPSent, previous.UDPSent),
		UDPErrors:      counterDelta(current.UDPErrors, previous.UDPErrors),
		UDPAccepted:    counterDelta(current.UDPAccepted, previous.UDPAccepted),
	}
}

func counterDelta(current, previous uint64) uint64 {
	if current < previous {
		return 0
	}
	return current - previous
}
