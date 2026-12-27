// SPDX-License-Identifier: GPL-3.0-or-later

// Package java monitors local Java applications when the Java job opts in.
package java

import (
	"context"
	_ "embed"
	"net"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/terminal"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/javafunc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

//go:embed "config_schema.json"
var configSchema string

//go:embed "charts.yaml"
var chartTemplateYAML string

// Creator registers the collector. Its plugin supplies the runtime paths.
func Creator(runtime RuntimeConfig) collectorapi.Creator {
	return collectorapi.Creator{
		InstancePolicy:  collectorapi.InstancePolicySingle,
		StoreFirst:      true,
		UseTickTime:     true,
		CreateV2:        func() collectorapi.CollectorV2 { return New(runtime) },
		Config:          func() any { return defaultConfig() },
		JobConfigSchema: configSchema,
		InputValidator:  configInput{},
		SharedFunctions: javafunc.Methods,
		MethodHandler:   javaFunctionHandler,
	}
}

func New(runtime RuntimeConfig) *Collector {
	if runtime.ProcDir == "" {
		runtime.ProcDir = procfs.Root
	}
	store := metrix.NewCollectorStore()

	c := &Collector{
		Config:       *defaultConfig(),
		runtime:      runtime,
		included:     matcher.TRUE(),
		store:        store,
		now:          time.Now,
		helper:       nativeHelper{},
		listen:       net.Listen,
		isTerminal:   terminal.IsTerminal,
		scanInterval: time.Minute,
		metrics:      newCollectorMetrics(store),
		ingress:      ingest.New(),
		credentials:  make(map[tokenHash]admission),
		targets:      make(map[string]targetState),
	}
	c.funcRouter = javafunc.NewRouter(functionDeps{
		collector: c,
	})
	return c
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	runtime    RuntimeConfig
	included   matcher.Matcher
	store      metrix.CollectorStore
	funcRouter funcapi.MethodHandler

	now          func() time.Time
	helper       helper
	listen       func(network, address string) (net.Listener, error)
	isTerminal   func() bool
	scanInterval time.Duration

	// Admission, removal, new observations and the displayed state share one
	// commit boundary. mu guards everything below.
	mu          sync.Mutex
	metrics     *collectorMetrics
	ingress     *ingest.Store
	credentials map[tokenHash]admission
	targets     map[string]targetState
}

func (c *Collector) Configuration() any { return c.Config }

func (c *Collector) Init(context.Context) error {
	included, err := c.validate()
	if err != nil {
		return err
	}
	c.included = included
	return nil
}

func (c *Collector) Check(context.Context) error {
	_, err := c.validate()
	return err
}

func (c *Collector) Run(ctx context.Context, ready func()) error { return c.run(ctx, ready) }

func (c *Collector) Collect(ctx context.Context) error { return c.collect(ctx) }

func (c *Collector) Cleanup(ctx context.Context) { c.funcRouter.Cleanup(ctx) }

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }
