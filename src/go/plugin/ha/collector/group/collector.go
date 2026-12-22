// SPDX-License-Identifier: GPL-3.0-or-later

// Package group implements the per-job module of the high availability plugin. One job is one group: its name is the
// group name, and its runtime connects the local member to its peers, decides its role and publishes the group's
// status.
package group

import (
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/memberlist"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/pkg/safefile"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

//go:embed charts.yaml
var charts string

//go:embed config_schema.json
var configSchema string

// Bounds and defaults of the timing options.
const (
	defaultHoldDown       = 10 * time.Second
	minHoldDown           = 2 * time.Second
	maxHoldDown           = 10 * time.Minute
	defaultFailureTimeout = 5 * time.Second
	minFailureTimeout     = 2 * time.Second
	maxFailureTimeout     = time.Minute
)

// Config is a group job's configuration: the group's name, its peer network and its timing.
type Config struct {
	Name               string `yaml:"name,omitempty"                json:"name"`
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	// Listen is the address of the group's peer listener, UDP and TCP. Empty: no network, a group of one.
	Listen string `yaml:"listen,omitempty" json:"listen"`
	// Advertise is the address peers use to reach this member, when it differs from Listen.
	Advertise string `yaml:"advertise,omitempty" json:"advertise"`
	// Peers are the members to join and rejoin, as host or host:port.
	Peers []string `yaml:"peers,omitempty" json:"peers"`
	// Key is the group key: base64 of 32 bytes. It is required with Listen.
	Key string `yaml:"key,omitempty" json:"key"`
	// HoldDown is how long no active member must be visible before this member takes over.
	HoldDown confopt.Duration `yaml:"hold_down,omitempty" json:"hold_down"`
	// FailureTimeout bounds the time to declare a silent member failed.
	FailureTimeout confopt.Duration `yaml:"failure_timeout,omitempty" json:"failure_timeout"`
}

// Dependencies are the process-owned inputs every group job borrows.
type Dependencies struct {
	// Registry receives the group's member and unit rows while its runtime runs.
	Registry *status.Registry
	// StateDir holds one state file per group.
	StateDir string
	// Member is this Agent's identity in every group.
	Member status.Identity
	// Ownership serves the local consumers' leases and the group's answers to them.
	Ownership *ownersvc.Service
}

// process is the state the group jobs of one plugin process share. Creator makes one, and the plugin calls Creator
// once per process.
type process struct {
	// listeners keeps two groups from claiming one port.
	listeners *listeners
	// carryOvers carries a member's decision state from a stopped runtime of a group to the next one.
	carryOvers *carryOvers
}

func newProcess() *process {
	return &process{
		listeners:  newListeners(),
		carryOvers: newCarryOvers(),
	}
}

// Creator returns the creator of the group module's jobs. They share deps and one process state.
func Creator(deps Dependencies) collectorapi.Creator {
	proc := newProcess()
	return collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return newCollector(deps, proc) },
		Config:          func() any { return &Config{} },
	}
}

func newCollector(deps Dependencies, proc *process) *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			HoldDown:       confopt.Duration(defaultHoldDown),
			FailureTimeout: confopt.Duration(defaultFailureTimeout),
		},
		deps:    deps,
		proc:    proc,
		store:   store,
		metrics: newCollectorMetrics(store.Write().SnapshotMeter("")),
		now:     time.Now,
		syncDir: safefile.SyncDir,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	deps    Dependencies
	proc    *process
	store   metrix.CollectorStore
	metrics collectorMetrics
	now     func() time.Time

	// peerCfg is the validated peer configuration; nil for a group without a listener.
	peerCfg *peer.Config
	// newTransport, when set, replaces the network transport; tests use it.
	newTransport transportFactory
	// syncDir makes a directory's entries durable: safefile.SyncDir outside tests.
	syncDir func(dir string) error

	mu     sync.Mutex
	latest *report // set by Run while it runs
}

// transportFactory creates a peer transport for a listen address; tests use it to inject network faults.
type transportFactory func(listen string) func() (memberlist.NodeAwareTransport, error)

var (
	_ collectorapi.CollectorV2                 = (*Collector)(nil)
	_ collectorapi.CollectorV2Runner           = (*Collector)(nil)
	_ collectorapi.StaticChartTemplateProvider = (*Collector)(nil)
)

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return charts }

// Init validates the configuration and the process inputs. It reads no state and opens nothing: configuration tests and
// replacement candidates run it while the group's current runtime is live.
func (c *Collector) Init(context.Context) error {
	if err := ownership.ValidateGroupName(c.Name); err != nil {
		return collectorapi.PermanentError(err)
	}
	switch {
	case c.deps.Registry == nil:
		return collectorapi.PermanentError(errors.New("group status registry is not configured"))
	case c.deps.StateDir == "":
		return collectorapi.PermanentError(errors.New("group state directory is not configured"))
	case c.deps.Member.ID == "":
		return collectorapi.PermanentError(errors.New("the Agent's unique ID is not available"))
	case c.proc == nil || c.deps.Ownership == nil:
		return collectorapi.PermanentError(errors.New("group process registries are not configured"))
	}
	if err := c.validateTiming(); err != nil {
		return collectorapi.PermanentError(err)
	}
	network, err := c.buildPeerConfig()
	if err != nil {
		return collectorapi.PermanentError(err)
	}
	if network != nil {
		if other := c.proc.listeners.Holder(network.Listen, c.Name); other != "" {
			return collectorapi.PermanentError(fmt.Errorf("listen port is used by group %q", other))
		}
	}
	c.peerCfg = network
	return nil
}

func (c *Collector) validateTiming() error {
	if d := c.HoldDown.Duration(); d < minHoldDown || d > maxHoldDown {
		return fmt.Errorf("hold_down must be between %v and %v", minHoldDown, maxHoldDown)
	}
	if d := c.FailureTimeout.Duration(); d < minFailureTimeout || d > maxFailureTimeout {
		return fmt.Errorf("failure_timeout must be between %v and %v", minFailureTimeout, maxFailureTimeout)
	}
	return nil
}

// buildPeerConfig validates the network options and returns the peer configuration, or nil when the group has no
// listener. Errors never include the key.
func (c *Collector) buildPeerConfig() (*peer.Config, error) {
	if c.Listen == "" {
		switch {
		case c.Advertise != "":
			return nil, errors.New("advertise requires listen")
		case len(c.Peers) > 0:
			return nil, errors.New("peers requires listen")
		}
		return nil, nil
	}
	if c.Key == "" {
		return nil, errors.New("key is required with listen")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(c.Key))
	if err != nil || len(key) != peer.KeySize {
		return nil, fmt.Errorf("key must be the base64 encoding of %d bytes", peer.KeySize)
	}
	cfg := &peer.Config{
		Group:          c.Name,
		ID:             c.deps.Member.ID,
		Name:           c.deps.Member.Name,
		Listen:         c.Listen,
		Advertise:      c.Advertise,
		Peers:          c.Peers,
		Key:            key,
		FailureTimeout: c.FailureTimeout.Duration(),
		Logger:         c.Logger,
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Check has nothing to detect: a group needs no remote source.
func (c *Collector) Check(context.Context) error { return nil }

// Cleanup has nothing to release: Run closes the listener and withdraws the group's status before it returns.
func (c *Collector) Cleanup(context.Context) {}
