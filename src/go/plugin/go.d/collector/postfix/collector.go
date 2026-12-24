// SPDX-License-Identifier: GPL-3.0-or-later

package postfix

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed config_schema.json
var configSchema string

//go:embed charts.yaml
var chartTemplateYAML string

func init() {
	collectorapi.Register("postfix", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	meter := store.Write().SnapshotMeter("")

	return &Collector{
		Config: Config{
			BinaryPath: "/usr/sbin/postqueue",
			Timeout:    confopt.Duration(time.Second * 2),
		},
		store:        store,
		queuedEmails: meter.Gauge("queued_emails"),
		queueSizeKiB: meter.Gauge("queue_size_kib"),
	}
}

type Config struct {
	UpdateEvery int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration `yaml:"timeout,omitempty"      json:"timeout"`
	BinaryPath  string           `yaml:"binary_path,omitempty"  json:"binary_path"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store        metrix.CollectorStore
	queuedEmails metrix.SnapshotGauge
	queueSizeKiB metrix.SnapshotGauge

	exec postqueueBinary
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	pq, err := c.initPostqueueExec()
	if err != nil {
		return fmt.Errorf("postqueue exec initialization: %w", err)
	}
	c.exec = pq

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	_, err := c.queryPostqueue(ctx)
	return err
}

func (c *Collector) Collect(ctx context.Context) error {
	stats, err := c.queryPostqueue(ctx)
	if err != nil {
		return err
	}

	c.queuedEmails.Observe(float64(stats.requests))
	c.queueSizeKiB.Observe(float64(stats.sizeKiB))
	return nil
}

func (c *Collector) Cleanup(context.Context) {}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
