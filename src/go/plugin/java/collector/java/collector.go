// SPDX-License-Identifier: GPL-3.0-or-later

// Package java monitors one local Java application per job.
package java

import (
	"context"
	_ "embed"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/terminal"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

// Creator registers the collector. Creating a job does not touch the host part.
func Creator(h *host.Host) collectorapi.Creator {
	return collectorapi.Creator{
		Defaults: collectorapi.Defaults{
			// Another program can hold the receiver's port for a while.
			AutoDetectionRetry: 60,
		},
		StoreFirst:      true,
		UseTickTime:     true,
		CreateV2:        func() collectorapi.CollectorV2 { return New(h) },
		Config:          func() any { return new(defaultConfig()) },
		JobConfigSchema: configSchema,
	}
}

func New(h *host.Host) *Collector {
	store := metrix.NewCollectorStore()

	return &Collector{
		Config:     defaultConfig(),
		store:      store,
		metrics:    newCollectorMetrics(store),
		host:       h,
		isTerminal: terminal.IsTerminal,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics *collectorMetrics

	host       *host.Host
	isTerminal func() bool
	// registration is set before the job is ready.
	registration *host.Registration
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error { return c.validate() }

// Check has nothing to try. An application without JVMs is a valid job.
func (c *Collector) Check(context.Context) error { return nil }

// Test is stricter than Check. The user wants to know whether the job will work.
func (c *Collector) Test(ctx context.Context) error {
	return c.host.Test(ctx, c.target(), host.Load(c.Load.Normalized()))
}

func (c *Collector) Run(ctx context.Context, ready func()) error { return c.run(ctx, ready) }

func (c *Collector) Collect(ctx context.Context) error { return c.collect(ctx) }

func (c *Collector) Cleanup(context.Context) {}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
