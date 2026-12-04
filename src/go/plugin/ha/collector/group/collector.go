// SPDX-License-Identifier: GPL-3.0-or-later

// Package group implements the per-job module of the high availability plugin.
// One job is one group: its name is the group name, and its runtime connects the
// local member to its peers, decides its role and publishes the group's status.
package group

import (
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

//go:embed charts.yaml
var charts string

//go:embed config_schema.json
var configSchema string

const maxGroupNameLen = 64

// Bounds and defaults of the timing options.
const (
	defaultHoldDown       = 10 * time.Second
	minHoldDown           = 2 * time.Second
	maxHoldDown           = 10 * time.Minute
	defaultFailureTimeout = 5 * time.Second
	minFailureTimeout     = 2 * time.Second
	maxFailureTimeout     = time.Minute
)

// The group name is a state file name and part of the peer handshake, so it is
// limited to characters that are safe in both. It is
// lowercase so that distinct groups keep distinct files on case-insensitive file
// systems, and it is not a Windows device name, which no file can have.
var (
	groupNameRE         = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	windowsDeviceNameRE = regexp.MustCompile(`^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)
)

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
	// Registry receives the group's member rows while its runtime runs.
	Registry *status.Registry
	// StateDir holds one state file per group.
	StateDir string
	// Member is this Agent's identity in every group.
	Member status.Member
	// Listeners keeps two groups from claiming one port.
	Listeners *Listeners
	// Handoffs carries a member's decision state from a stopped runtime of a group to the next one.
	Handoffs *Handoffs
	// Ownership serves the local consumers' leases and the group's answers to them.
	Ownership *ownersvc.Service
}

func Creator(deps Dependencies) collectorapi.Creator {
	return collectorapi.Creator{
		JobConfigSchema: configSchema,
		CreateV2:        func() collectorapi.CollectorV2 { return New(deps) },
		Config:          func() any { return &Config{} },
	}
}

func New(deps Dependencies) *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			HoldDown:       confopt.Duration(defaultHoldDown),
			FailureTimeout: confopt.Duration(defaultFailureTimeout),
		},
		deps:    deps,
		store:   store,
		metrics: newCollectorMetrics(store.Write().SnapshotMeter("")),
		now:     time.Now,
	}
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	deps    Dependencies
	store   metrix.CollectorStore
	metrics collectorMetrics
	now     func() time.Time

	// network is the validated peer configuration; nil for a group without a listener.
	network *peer.Config
	// newTransport, when set, replaces the network transport; tests use it.
	newTransport transportFactory

	mu    sync.Mutex
	local *localState // set by Run while it runs
}

var (
	_ collectorapi.CollectorV2                 = (*Collector)(nil)
	_ collectorapi.CollectorV2Runner           = (*Collector)(nil)
	_ collectorapi.StaticChartTemplateProvider = (*Collector)(nil)
)

func (c *Collector) Configuration() any                 { return c.Config }
func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }
func (c *Collector) ChartTemplateYAML() string          { return charts }

// Init validates the configuration and the process inputs. It reads no state and
// opens nothing: configuration tests and replacement candidates run it while the
// group's current runtime is live.
func (c *Collector) Init(context.Context) error {
	if err := validateGroupName(c.Name); err != nil {
		return collectorapi.PermanentError(err)
	}
	switch {
	case c.deps.Registry == nil:
		return collectorapi.PermanentError(errors.New("group status registry is not configured"))
	case c.deps.StateDir == "":
		return collectorapi.PermanentError(errors.New("group state directory is not configured"))
	case c.deps.Member.ID == "":
		return collectorapi.PermanentError(errors.New("the Agent's unique ID is not available"))
	case c.deps.Listeners == nil || c.deps.Handoffs == nil || c.deps.Ownership == nil:
		return collectorapi.PermanentError(errors.New("group process registries are not configured"))
	}
	if err := c.validateTiming(); err != nil {
		return collectorapi.PermanentError(err)
	}
	network, err := c.peerConfig()
	if err != nil {
		return collectorapi.PermanentError(err)
	}
	if network != nil {
		if other := c.deps.Listeners.Holder(network.Listen, c.Name); other != "" {
			return collectorapi.PermanentError(fmt.Errorf("listen port is used by group %q", other))
		}
	}
	c.network = network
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

// peerConfig validates the network options and returns the peer configuration, or nil when the group has no
// listener. Errors never include the key.
func (c *Collector) peerConfig() (*peer.Config, error) {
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

func validateGroupName(name string) error {
	switch {
	case name == "":
		return errors.New("group name is empty")
	case len(name) > maxGroupNameLen:
		return fmt.Errorf("group name exceeds %d characters", maxGroupNameLen)
	case !groupNameRE.MatchString(name):
		return errors.New("group name must contain only lowercase letters, digits, '_' and '-', " +
			"and start with a letter or digit")
	case windowsDeviceNameRE.MatchString(name):
		return fmt.Errorf("group name %q is reserved", name)
	}
	return nil
}
