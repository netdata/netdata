// SPDX-License-Identifier: GPL-3.0-or-later

// Package java monitors local Java applications after explicit host consent.
package java

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"net"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/terminal"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/consent"
)

//go:embed charts.yaml
var charts string

const sourceMaxAge = 5 * time.Second

type Collector struct {
	collectorapi.Base
	runtime      RuntimeConfig
	store        metrix.CollectorStore
	metrics      instruments
	now          func() time.Time
	helper       helper
	listen       func(network, address string) (net.Listener, error)
	isTerminal   func() bool
	readPolicy   func() (consent.Policy, error)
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
	return &Collector{
		runtime:      runtime,
		store:        store,
		metrics:      newInstruments(store),
		ingress:      ingest.New(),
		now:          time.Now,
		helper:       nativeHelper{},
		listen:       net.Listen,
		isTerminal:   terminal.IsTerminal,
		readPolicy:   consent.Read,
		scanInterval: time.Minute,
		credentials:  make(map[[sha256.Size]byte]admission),
		targets:      make(map[string]targetState),
	}
}

func (c *Collector) Configuration() any         { return struct{}{} }
func (c *Collector) Init(context.Context) error { return c.runtime.validate() }
func (c *Collector) Check(context.Context) error {
	_, err := c.policy()
	return err
}
func (c *Collector) Run(ctx context.Context, ready func()) error { return c.run(ctx, ready) }
func (c *Collector) Cleanup(context.Context)                     {}
func (c *Collector) MetricStore() metrix.CollectorStore          { return c.store }
func (c *Collector) ChartTemplateYAML() string                   { return charts }
