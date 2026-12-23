// SPDX-License-Identifier: GPL-3.0-or-later

// Package collector monitors local Java applications after explicit host consent.
package collector

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/terminal"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/consent"
	"github.com/netdata/netdata/go/plugins/plugin/java/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
	"github.com/netdata/netdata/go/plugins/plugin/java/protocol"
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
		scanInterval: 5 * time.Second,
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

func (c *Collector) Collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	policy, err := c.policy()
	if err != nil {
		return err
	}
	// Collect may be the only check to see a short exclusion. Discard
	// admission and source baselines together, as the guard would.
	for _, a := range c.credentials {
		if !policy.Allows(a.uid) {
			c.revokeLocked(a.instance)
		}
	}
	var published []ingest.Application
	for _, app := range c.ingress.Collect(c.now(), sourceMaxAge) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if target, ok := c.targets[app.Instance]; ok && policy.Allows(target.UID) {
			published = append(published, app)
		}
	}
	c.metrics.writeCycle(published)
	return nil
}

func (c *Collector) Applications() []javafunc.Application {
	c.mu.Lock()
	defer c.mu.Unlock()
	policy, err := c.policy()
	if err != nil {
		return nil
	}
	observed := make(map[string]ingest.Application)
	for _, app := range c.ingress.Snapshot(c.now(), sourceMaxAge) {
		observed[app.Instance] = app
	}
	rows := make([]javafunc.Application, 0, len(c.targets))
	for key, t := range c.targets {
		row := javafunc.Application{Name: t.Application, PID: t.PID, Instance: key, Status: t.Status, Detail: t.Detail,
			HTTP: "Not observed", Pools: "Not observed", LastSample: "Never", Restart: t.Residual}
		if !policy.Allows(t.UID) {
			row.Status, row.Detail = "Excluded", "Service account excluded by local policy"
		} else if app, ok := observed[key]; ok {
			row.HTTP, row.Pools = app.HTTP, app.Pools
			if !app.LastSeen.IsZero() {
				row.LastSample = app.LastSeen.UTC().Format(time.RFC3339)
			}
			if t.Status == protocol.Attached || t.Status == protocol.Unknown {
				switch {
				case app.Fresh:
					row.Status = "Collecting"
				case !app.LastSeen.IsZero():
					row.Status = "No fresh data"
				case t.Status == protocol.Attached:
					row.Status = "Waiting for data"
				}
			}
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].PID < rows[j].PID })
	return rows
}
