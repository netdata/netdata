// SPDX-License-Identifier: GPL-3.0-or-later

// Package group implements the per-job module of the high availability plugin.
// One job is one group: its name is the group name, and its runtime holds the
// local member's role and takeover epoch.
package group

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

//go:embed charts.yaml
var charts string

//go:embed config_schema.json
var configSchema string

const maxGroupNameLen = 64

// The group name is a state file name and, once groups have peers, part of
// their handshake, so it is limited to characters that are safe in both. It is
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
}

// Dependencies are the process-owned inputs every group job borrows.
type Dependencies struct {
	// Registry receives the group's member rows while its runtime runs.
	Registry *status.Registry
	// StateDir holds one state file per group.
	StateDir string
	// Member is this Agent's identity in every group.
	Member status.Member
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

	mu    sync.Mutex
	local *status.MemberState // set by Run once the member holds its role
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
	}
	return nil
}

// Check has nothing to detect: a group needs no remote source.
func (c *Collector) Check(context.Context) error { return nil }

// Cleanup has nothing to release: Run withdraws the group's status before it returns.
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
