// SPDX-License-Identifier: GPL-3.0-or-later

// Package disk reports the distribution of completed block request latencies.
package disk

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	probe "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/disk"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed charts.yaml
var charts string

//go:embed config_schema.json
var configSchema string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery int `yaml:"update_every,omitempty" json:"update_every"`
}

func Register(reg collectorapi.Registry) {
	reg.Register("disk", collectorapi.Creator{
		Defaults:        collectorapi.Defaults{UpdateEvery: defaultUpdateEvery, Disabled: true},
		InstancePolicy:  collectorapi.InstancePolicySingle,
		CreateV2:        func() collectorapi.CollectorV2 { return newCollector() },
		Config:          func() any { return &Config{} },
		JobConfigSchema: configSchema,
	})
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	path       string
	bootID     string
	readBootID func() (string, error)
	open       func() (probe.Reader, error)
	reader     probe.Reader
	enrolled   map[uint64]enrollment
	store      metrix.CollectorStore
	meter      metrix.SnapshotMeter
	latency    metrix.SnapshotHistogram
}

type enrollment struct {
	device  probe.Device
	dropped uint64
}

func newCollector() *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	return &Collector{
		Config:     Config{UpdateEvery: defaultUpdateEvery},
		path:       "/sys/block",
		readBootID: kernelBootID,
		open:       probe.Open,
		enrolled:   make(map[uint64]enrollment),
		store:      store,
		meter:      meter,
		latency:    meter.Histogram("io_request_latency_microseconds"),
	}
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return charts }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "disk", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error  { return ctx.Err() }
func (c *Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bootID, err := c.readBootID()
	if err != nil {
		return fmt.Errorf("read kernel boot ID: %w", err)
	}
	reader, err := c.open()
	if err != nil {
		return fmt.Errorf("attach disk request probes: %w", err)
	}
	c.reader = reader
	c.bootID = bootID
	if err := c.sample(ctx, false); err != nil {
		return err
	}
	ready()
	<-ctx.Done()
	return ctx.Err()
}

func (c *Collector) Collect(ctx context.Context) error { return c.sample(ctx, true) }

func (c *Collector) sample(ctx context.Context, publish bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.reader == nil {
		return errors.New("disk request probes are not attached")
	}
	devices, err := discover(c.path)
	if err != nil {
		return fmt.Errorf("discover block devices: %w", err)
	}
	for seq, old := range c.enrolled {
		if _, ok := devices[seq]; !ok {
			if err := c.reader.Forget(old.device); err != nil {
				return err
			}
			delete(c.enrolled, seq)
		}
	}
	var unmatched uint64
	// A later disk read can fail after we advance an earlier disk's baseline.
	defer func() {
		if unmatched > 0 {
			c.Limit("disk-unmatched", 1, time.Minute).Warningf("missed the first dispatch of %d completed disk requests since the previous sample", unmatched)
		}
	}()
	for seq, disk := range devices {
		if err := ctx.Err(); err != nil {
			return err
		}
		s, err := c.reader.Read(disk.id)
		if err != nil {
			return err
		}
		unmatched += s.Dropped - c.enrolled[seq].dropped
		c.enrolled[seq] = enrollment{device: disk.id, dropped: s.Dropped}
		if publish {
			labels := c.meter.LabelSet(
				metrix.Label{Key: "device", Value: disk.name},
				metrix.Label{Key: "device_number", Value: fmt.Sprintf("%d:%d", disk.id.Major, disk.id.Minor)},
				metrix.Label{Key: "boot_id", Value: c.bootID},
				metrix.Label{Key: "diskseq", Value: strconv.FormatUint(seq, 10)},
			)
			c.latency.ObservePoint(histogramPoint(s), labels)
		}
	}
	return nil
}

func histogramPoint(s probe.Snapshot) metrix.HistogramPoint {
	// Metrix expects cumulative counts at finite bounds and derives the overflow
	// bucket from Count. The kernel increments just one bucket per completion.
	point := metrix.HistogramPoint{Sum: float64(s.SumNanoseconds) / 1000, Buckets: make([]metrix.BucketPoint, len(s.Buckets)-1)}
	var count uint64
	for i := range point.Buckets {
		count += s.Buckets[i]
		point.Buckets[i] = metrix.BucketPoint{UpperBound: float64(uint64(2) << i), CumulativeCount: float64(count)}
	}
	point.Count = float64(count + s.Buckets[len(s.Buckets)-1])
	return point
}

func (c *Collector) Cleanup(context.Context) {
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
	clear(c.enrolled)
}
