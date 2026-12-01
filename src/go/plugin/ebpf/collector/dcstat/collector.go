// SPDX-License-Identifier: GPL-3.0-or-later

// Package dcstat reports host-wide Linux directory-cache activity.
package dcstat

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dcstat"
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
	reg.Register("dcstat", collectorapi.Creator{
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
		Config:    Config{UpdateEvery: defaultUpdateEvery},
		store:     store,
		ratio:     meter.Gauge("directory_cache_hit_ratio"),
		reference: meter.Gauge("directory_cache_references"),
		slow:      meter.Gauge("directory_cache_slow_lookups"),
		miss:      meter.Gauge("directory_cache_misses"),
		open:      native.Open,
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

	open     func() (native.Reader, error)
	reader   native.Reader
	previous native.Snapshot
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return chartTemplate }

// Reject remote bindings during job decoding, including for disabled jobs.
func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	job := struct {
		Config `yaml:",inline"`
		Vnode  string `yaml:"vnode"`
	}{Config: c.Config}
	if err := decode(&job); err != nil {
		return err
	}
	if job.Vnode != "" {
		return errors.New("dcstat collects only from the local host. Remove vnode from the job configuration")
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
		return fmt.Errorf("attach directory cache probes: %w", err)
	}
	if err := ctx.Err(); err != nil {
		reader.Close()
		return err
	}

	// Readiness hands the reader to Collect. Cleanup closes it after the
	// managed runner and any in-flight collection have exited.
	c.reader = reader
	c.previous = native.Snapshot{}
	ready()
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
	current, err := c.reader.Read()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return fmt.Errorf("read directory cache counters: %w", err)
	}

	// The ratio follows the attachment lifetime. Count charts show deltas
	// from the last successful snapshot, starting from zero after attachment.
	c.ratio.Observe(hitRatio(current.Reference, current.Miss))
	c.reference.Observe(intervalCount(current.Reference, c.previous.Reference))
	c.slow.Observe(intervalCount(current.Slow, c.previous.Slow))
	c.miss.Observe(intervalCount(current.Miss, c.previous.Miss))
	c.previous = current
	return nil
}

func (c *Collector) Cleanup(context.Context) {
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
}

func hitRatio(reference, miss uint64) metrix.SampleValue {
	if reference == 0 {
		return 0
	}
	hits := reference - min(miss, reference)
	return metrix.SampleValue(int64(float64(hits) / float64(reference) * 100))
}

func intervalCount(current, previous uint64) metrix.SampleValue {
	if current < previous {
		return 0
	}
	return metrix.SampleValue(int64(current - previous))
}
