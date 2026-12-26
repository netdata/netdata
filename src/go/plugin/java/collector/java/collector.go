// SPDX-License-Identifier: GPL-3.0-or-later

// Package java monitors local Java applications when the Java job opts in.
package java

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"net"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/terminal"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/javafunc"
)

//go:embed charts.yaml
var charts string

//go:embed config_schema.json
var schema string

func Creator(runtime RuntimeConfig) collectorapi.Creator {
	return collectorapi.Creator{
		InstancePolicy:  collectorapi.InstancePolicySingle,
		StoreFirst:      true,
		UseTickTime:     true,
		CreateV2:        func() collectorapi.CollectorV2 { return New(runtime) },
		Config:          func() any { return defaultConfig() },
		JobConfigSchema: schema,
		InputValidator:  configInput{},
		SharedFunctions: javafunc.Methods,
		MethodHandler:   javaFunctionHandler,
	}
}

const sourceMaxAge = 5 * time.Second

type Collector struct {
	collectorapi.Base
	Config       `yaml:",inline" json:""`
	excluded     map[uint32]bool
	runtime      RuntimeConfig
	store        metrix.CollectorStore
	funcRouter   funcapi.MethodHandler
	metrics      instruments
	now          func() time.Time
	helper       helper
	listen       func(network, address string) (net.Listener, error)
	isTerminal   func() bool
	scanInterval time.Duration

	// Admission, removal, new observations and the coverage view share one commit boundary.
	mu          sync.Mutex
	ingress     *ingest.Store
	credentials map[[sha256.Size]byte]admission
	targets     map[string]targetState
}

func New(runtime RuntimeConfig) *Collector {
	if runtime.ProcDir == "" {
		runtime.ProcDir = "/proc"
	}
	store := metrix.NewCollectorStore()
	c := &Collector{
		runtime:      runtime,
		store:        store,
		metrics:      newInstruments(store),
		ingress:      ingest.New(),
		now:          time.Now,
		helper:       nativeHelper{},
		listen:       net.Listen,
		isTerminal:   terminal.IsTerminal,
		Config:       *defaultConfig(),
		scanInterval: time.Minute,
		credentials:  make(map[[sha256.Size]byte]admission),
		targets:      make(map[string]targetState),
	}
	c.funcRouter = javafunc.NewRouter(functionDeps{
		collector: c,
	})
	return c
}

func (c *Collector) Init(context.Context) error {
	excluded, err := c.validate()
	if err != nil {
		return err
	}
	c.excluded = excluded
	return nil
}

func (c *Collector) Check(context.Context) error {
	_, err := c.validate()
	return err
}

func (c *Collector) Configuration() any                          { return c.Config }
func (c *Collector) Run(ctx context.Context, ready func()) error { return c.run(ctx, ready) }
func (c *Collector) Cleanup(ctx context.Context)                 { c.funcRouter.Cleanup(ctx) }
func (c *Collector) MetricStore() metrix.CollectorStore          { return c.store }
func (c *Collector) ChartTemplateYAML() string                   { return charts }
