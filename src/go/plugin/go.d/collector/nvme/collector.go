// SPDX-License-Identifier: GPL-3.0-or-later

package nvme

import (
	"context"
	_ "embed"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/nvme/nvmefunc"
)

// defaultUpdateEvery is the module's collection interval in seconds.
const defaultUpdateEvery = 10

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

func init() {
	collectorapi.Register("nvme", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: defaultUpdateEvery,
		},
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: nvmeMethods,
		MethodHandler:   nvmeFunctionHandler,
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	c := &Collector{
		Config: Config{
			Timeout: confopt.Duration(time.Second * 2),
		},
		store:   store,
		metrics: newControllerMetrics(store),
	}
	c.funcRouter = nvmefunc.NewRouter(functionDeps{
		snapshot: &c.snapshot,
	})
	return c
}

type Config struct {
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	store   metrix.CollectorStore
	metrics controllerMetrics
	cli     nvmeCLI

	// controllers maps each controller device path to its chart labels and table row.
	controllers map[string]*controller
	listedAt    time.Time
	nextList    time.Time

	// snapshot is the latest collection, served by the NVMe Devices Function.
	snapshot   atomic.Pointer[nvmefunc.Snapshot]
	funcRouter funcapi.MethodHandler
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	cli, err := c.initNVMeCLI()
	if err != nil {
		return fmt.Errorf("init nvme-cli exec: %w", err)
	}
	c.cli = cli

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return c.poll(ctx, true)
}

func (c *Collector) Collect(ctx context.Context) error {
	err := c.poll(ctx, false)
	// A failed collection is published too, so the table shows the controllers
	// whose health log was not read instead of their last values.
	if ctx.Err() == nil {
		c.snapshot.Store(c.newSnapshot())
	}
	return err
}

func (c *Collector) Cleanup(ctx context.Context) {
	c.snapshot.Store(nil)
	if c.funcRouter != nil {
		c.funcRouter.Cleanup(ctx)
	}
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
