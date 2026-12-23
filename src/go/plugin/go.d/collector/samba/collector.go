// SPDX-License-Identifier: GPL-3.0-or-later

package samba

import (
	"context"
	_ "embed"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

func init() {
	collectorapi.Register("samba", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	return &Collector{
		Config: Config{
			Timeout: confopt.Duration(2 * time.Second),
		},
		store: metrix.NewCollectorStore(),
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	exec    smbStatusBinary
	store   metrix.CollectorStore
	metrics *profileMetrics
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Init(context.Context) error {
	c.exec = newSmbStatusBinary(c.Timeout.Duration(), c.Logger)
	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.readProfile(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	values, err := c.readProfile(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(values)
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
