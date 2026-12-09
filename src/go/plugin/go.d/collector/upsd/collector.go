// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import (
	"context"
	_ "embed"
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("upsd", collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Address: "127.0.0.1:3493",
			Timeout: confopt.Duration(time.Second * 2),
		},
		newUpsdConn: newUpsdConn,
		store:       store,
		metrics:     newUPSMetrics(store),
	}
}

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	Username           string           `yaml:"username,omitempty"            json:"username"`
	Password           string           `yaml:"password,omitempty"            json:"password"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics upsMetrics

	conn        upsdConn
	newUpsdConn func(Config) upsdConn

	// charts holds the UPSs of the last usable poll, by name.
	charts map[string]*upsCharts
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if c.Address == "" {
		return errors.New("config: 'address' not set")
	}
	return nil
}

func (c *Collector) Check(context.Context) error {
	units, err := c.listUPSUnits()
	if err != nil {
		return err
	}
	if !anyReading(units) {
		return errors.New("no metrics collected")
	}
	// Keep what detection saw: a reading present now may be missing on the first collection.
	c.updateCharts(units)
	return nil
}

func (c *Collector) Collect(context.Context) error {
	return c.collect()
}

func (c *Collector) Cleanup(context.Context) {
	if c.conn == nil {
		return
	}
	if err := c.conn.disconnect(); err != nil {
		c.Warningf("error on disconnect: %v", err)
	}
	c.conn = nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
