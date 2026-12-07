// SPDX-License-Identifier: GPL-3.0-or-later

// Package dns supplies recent DNS queries to the installed network viewer.
package dns

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnsshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/jobconfig"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

const defaultUpdateEvery = 10

type Config struct {
	UpdateEvery int `yaml:"update_every,omitempty" json:"update_every"`
}

func Register(reg collectorapi.Registry) {
	reg.Register("dns", collectorapi.Creator{
		Defaults: collectorapi.Defaults{
			UpdateEvery:        defaultUpdateEvery,
			AutoDetectionRetry: 5,
			Disabled:           true,
		},
		InstancePolicy:  collectorapi.InstancePolicySingle,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		JobConfigSchema: configSchema,
	})
}

type packetReader interface {
	Pump() error
	Snapshot() ([]native.Flow, error)
	Close()
}

type publisher interface {
	Publish([]native.Flow) error
	Close()
}

func New() *Collector {
	return &Collector{
		Config:     Config{UpdateEvery: defaultUpdateEvery},
		store:      metrix.NewCollectorStore(),
		openReader: func() (packetReader, error) { return native.Open() },
		openWriter: func(interval int) (publisher, error) { return dnsshm.Open(interval) },
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store      metrix.CollectorStore
	templates  *chartengine.TemplateSet
	openReader func() (packetReader, error)
	openWriter func(int) (publisher, error)
	reader     packetReader
	writer     publisher
}

func (c *Collector) Configuration() any                         { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore         { return c.store }
func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }
func (*Collector) Check(ctx context.Context) error              { return ctx.Err() }

func (c *Collector) UnmarshalYAML(decode func(any) error) error {
	return jobconfig.DecodeLocal(decode, "dns", &c.Config)
}

func (c *Collector) Init(ctx context.Context) error {
	if c.UpdateEvery < 1 || c.UpdateEvery > 20 {
		return errors.New("update_every must be between 1 and 20 seconds")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	c.templates, err = chartengine.NewTemplateSet(chartengine.TemplateSetSpec{})
	return err
}

func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reader, err := c.openReader()
	if err != nil {
		return fmt.Errorf("start DNS packet capture: %w", err)
	}
	c.reader = reader
	if err := ctx.Err(); err != nil {
		return err
	}
	writer, err := c.openWriter(c.UpdateEvery)
	if err != nil {
		return fmt.Errorf("open DNS shared memory: %w", err)
	}
	c.writer = writer
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writer.Publish(nil); err != nil {
		return fmt.Errorf("publish initial DNS snapshot: %w", err)
	}
	ready()
	for ctx.Err() == nil {
		if err := reader.Pump(); err != nil {
			return fmt.Errorf("read DNS packets: %w", err)
		}
	}
	return ctx.Err()
}

func (c *Collector) Collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.reader == nil || c.writer == nil {
		return errors.New("DNS capture is unavailable")
	}
	rows, err := c.reader.Snapshot()
	if err != nil {
		return fmt.Errorf("snapshot DNS queries: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.writer.Publish(rows)
}

// The framework joins acquisition and collection before releasing the job.
func (c *Collector) Cleanup(context.Context) {
	if c.writer != nil {
		c.writer.Close()
		c.writer = nil
	}
	if c.reader != nil {
		c.reader.Close()
		c.reader = nil
	}
}
