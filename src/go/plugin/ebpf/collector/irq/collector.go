// SPDX-License-Identifier: GPL-3.0-or-later

// Package irq reports host time spent servicing software and hardware interrupts.
package irq

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	irqprobe "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/irq"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed softirq.yaml
var softCharts string

//go:embed hardirq.yaml
var hardCharts string

//go:embed config_schema.json
var configSchema string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery int `yaml:"update_every,omitempty" json:"update_every"`
}

func Register(reg collectorapi.Registry) {
	register := func(name string, charts string, open func() (irqprobe.Reader, error)) {
		reg.Register(name, collectorapi.Creator{
			Defaults:        collectorapi.Defaults{UpdateEvery: defaultUpdateEvery, Disabled: true},
			InstancePolicy:  collectorapi.InstancePolicySingle,
			CreateV2:        func() collectorapi.CollectorV2 { return newCollector(name, charts, open) },
			Config:          func() any { return &Config{} },
			JobConfigSchema: configSchema,
		})
	}
	register("softirq", softCharts, irqprobe.OpenSoftIRQ)
	register("hardirq", hardCharts, func() (irqprobe.Reader, error) { return irqprobe.OpenHardIRQ() })
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	name, charts string
	open         func() (irqprobe.Reader, error)
	reader       irqprobe.Reader
	store        metrix.CollectorStore
	meter        metrix.SnapshotMeter
	handlerTime  metrix.SnapshotCounter
	devices      deviceInventory
	lastDropped  uint64
}

func newCollector(name, charts string, open func() (irqprobe.Reader, error)) *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")
	return &Collector{
		Config: Config{UpdateEvery: defaultUpdateEvery},
		name:   name,
		charts: charts,
		open:   open,
		store:  store,
		meter:  meter,
		// A new baseline is a reset even near the Agent's 32-bit integer wrap boundary.
		handlerTime: meter.Counter("handler_time_nanoseconds", metrix.WithFloat(true)),
	}
}

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return c.charts }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, c.name, &c.Config)
}

func (c *Collector) Init(ctx context.Context) error  { return ctx.Err() }
func (c *Collector) Check(ctx context.Context) error { return ctx.Err() }

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reader, err := c.open()
	if err != nil {
		return fmt.Errorf("attach %s probes: %w", c.name, err)
	}
	if err := ctx.Err(); err != nil {
		reader.Close()
		return err
	}
	c.reader = reader
	ready()
	<-ctx.Done()
	return ctx.Err()
}

func (c *Collector) Collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.reader == nil {
		return errors.New("IRQ probes are not attached")
	}
	snapshot, err := c.reader.Read()
	if err != nil {
		c.devices.interrupted = true
		return fmt.Errorf("read %s handler times: %w", c.name, err)
	}
	var devices []deviceTime
	if hard, ok := c.reader.(irqprobe.HardReader); ok {
		devices, err = c.sampleDevices(hard, snapshot)
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for name, nanoseconds := range snapshot.Vectors {
		c.observe(nanoseconds, metrix.Label{Key: "irq", Value: name})
	}
	for _, dev := range devices {
		source := metrix.Label{Key: "irq", Value: strconv.FormatUint(uint64(dev.number), 10)}
		if dev.handlers == "" {
			c.observe(dev.nanoseconds, source)
		} else {
			// Commas become periods in Agent chart labels. Keep shared handlers distinguishable.
			handlers := strings.ReplaceAll(dev.handlers, ",", " + ")
			c.observe(dev.nanoseconds, source, metrix.Label{Key: "handlers", Value: handlers})
		}
	}
	return nil
}

func (c *Collector) sampleDevices(reader irqprobe.HardReader, snapshot irqprobe.Snapshot) ([]deviceTime, error) {
	devices, stale, err := c.devices.sample(snapshot.Devices)
	if err != nil {
		return nil, fmt.Errorf("identify hardware IRQs: %w", err)
	}
	if len(stale) > 0 {
		if err := reader.PruneDevices(stale); err != nil {
			c.devices.interrupted = true
			return nil, fmt.Errorf("release retired hardware IRQ counters: %w", err)
		}
	}
	if snapshot.DroppedDeviceSamples > c.lastDropped {
		c.Limit("hardirq-device-misses", 1, time.Hour).Warningf(
			"hardware IRQ map has missed %d handler entries since startup", snapshot.DroppedDeviceSamples)
	}
	c.lastDropped = snapshot.DroppedDeviceSamples
	return devices, nil
}

func (c *Collector) observe(nanoseconds uint64, labels ...metrix.Label) {
	c.handlerTime.ObserveTotal(metrix.SampleValue(nanoseconds), c.meter.LabelSet(labels...))
}

func (c *Collector) Cleanup(context.Context) {
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
	c.devices = deviceInventory{path: c.devices.path, sysfsPath: c.devices.sysfsPath}
	c.lastDropped = 0
}
