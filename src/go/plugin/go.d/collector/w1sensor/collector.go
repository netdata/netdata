// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("w1sensor", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 1,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	return &Collector{
		Config: Config{
			SensorsPath: "/sys/bus/w1/devices",
		},
		store: metrix.NewCollectorStore(),
	}
}

type Config struct {
	UpdateEvery int    `yaml:"update_every,omitempty" json:"update_every"`
	SensorsPath string `yaml:"sensors_path,omitempty" json:"sensors_path"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store        metrix.CollectorStore
	sensors      map[string]metrix.SnapshotMeasureSetGauge
	sensorCharts *charttpl.Spec
	templates    *chartengine.TemplateSet
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if c.SensorsPath == "" {
		return errors.New("config: no sensors path specified")
	}

	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode sensor charts: %w", err)
	}
	c.sensors = make(map[string]metrix.SnapshotMeasureSetGauge)
	c.sensorCharts = spec
	c.templates, err = chartengine.NewTemplateSet(chartengine.TemplateSetSpec{})
	return err
}

func (c *Collector) Check(ctx context.Context) error {
	readings, err := c.readSensors(ctx)
	if err != nil {
		return err
	}
	return c.addSensors(readings)
}

func (c *Collector) Collect(ctx context.Context) error {
	// Keep sensors discovered before a later file failed, but publish no
	// readings from a failed poll. Their charts appear on the next success.
	readings, readErr := c.readSensors(ctx)
	if err := c.addSensors(readings); err != nil {
		return err
	}
	if readErr != nil {
		return readErr
	}

	// V1 kept every detected sensor's chart, including those seen only during Check.
	for id, sensor := range c.sensors {
		temp, ok := readings[id]
		if !ok {
			temp = math.NaN()
		}
		sensor.ObservePoint(metrix.MeasureSetPoint{
			Values: []metrix.SampleValue{temp},
		})
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }
