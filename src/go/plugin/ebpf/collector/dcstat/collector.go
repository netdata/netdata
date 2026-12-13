// SPDX-License-Identifier: GPL-3.0-or-later

// Package dcstat reports host-wide Linux directory-cache activity.
package dcstat

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachemetrics"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dcstat"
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
	UpdateEvery int  `yaml:"update_every,omitempty" json:"update_every"`
	CollectPIDs bool `yaml:"collect_pids,omitempty" json:"collect_pids,omitempty"`
}

func Register(reg collectorapi.Registry, publisher *pidpublish.Service) {
	reg.Register("dcstat", collectorapi.Creator{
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
		Config:    Config{UpdateEvery: defaultUpdateEvery},
		store:     store,
		ratio:     meter.Gauge("directory_cache_hit_ratio"),
		reference: meter.Gauge("directory_cache_references"),
		slow:      meter.Gauge("directory_cache_slow_lookups"),
		miss:      meter.Gauge("directory_cache_misses"),
		ringDrops: meter.Counter("dcstat_pid_ring_drops"),
		open:      native.Open,
		startPIDs: func(updateEvery int) (pidOutput, error) {
			return publisher.StartDCStat(updateEvery)
		},
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store     metrix.CollectorStore
	ratio     metrix.SnapshotGauge
	reference metrix.SnapshotGauge
	slow      metrix.SnapshotGauge
	miss      metrix.SnapshotGauge
	ringDrops metrix.SnapshotCounter

	open       func(bool) (native.Reader, error)
	startPIDs  func(int) (pidOutput, error)
	pidSources pidtracker.Sources
	pids       pidtracker.Collection
	reader     native.Reader
	previous   native.LookupCounters
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "dcstat", &c.Config)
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
		return fmt.Errorf("attach directory cache probes: %w", err)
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
			return errors.New("directory cache reader does not support PID collection")
		}
		output, err := c.startPIDs(c.UpdateEvery)
		if err != nil {
			reader.Close()
			return fmt.Errorf("start directory cache PID publication: %w", err)
		}
		if err := ctx.Err(); err != nil {
			output.Close()
			reader.Close()
			return err
		}
		if events != nil {
			tracker := newPIDTracker(output, c.pidSources)
			c.pids = tracker
			runPIDs = func(ctx context.Context) error { return events.RunPIDs(ctx, tracker.Consume) }
		} else {
			c.pids = newPIDMapTracker(counts, output, c.pidSources)
		}
	}

	// Readiness hands the reader to Collect. Cleanup closes it after the
	// managed runner and any in-flight collection have exited.
	c.reader = reader
	c.previous = native.LookupCounters{}
	ready()
	if runPIDs != nil {
		err := runPIDs(ctx)
		if ctx.Err() == nil {
			c.pids.Close()
			if err == nil {
				err = errors.New("PID event reader stopped")
			}
			c.Warningf("collect directory cache PID events: %v", err)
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
		return errors.New("directory cache probes are not attached")
	}
	current, globalErr := c.reader.Read()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.pids != nil {
		pidErr := c.pids.Collect(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		if pidErr != nil {
			c.Limit("dcstat-pids", 1, time.Minute).Warningf("collect directory cache PID data: %v", pidErr)
		}
	}
	if globalErr != nil {
		return fmt.Errorf("read directory cache counters: %w", globalErr)
	}

	// The ratio follows the attachment lifetime. Count charts show deltas
	// from the last successful snapshot, starting from zero after attachment.
	c.ratio.Observe(metrix.SampleValue(cachemetrics.HitRatio(current.Reference, current.Miss, 0)))
	c.reference.Observe(intervalCount(current.Reference, c.previous.Reference))
	c.slow.Observe(intervalCount(current.Slow, c.previous.Slow))
	c.miss.Observe(intervalCount(current.Miss, c.previous.Miss))
	if _, ring := c.reader.(native.PIDReader); ring {
		c.ringDrops.ObserveTotal(metrix.SampleValue(current.RingDrops))
	}
	c.previous = current.LookupCounters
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

func intervalCount(current, previous uint64) metrix.SampleValue {
	if current < previous {
		return 0
	}
	return metrix.SampleValue(int64(current - previous))
}
