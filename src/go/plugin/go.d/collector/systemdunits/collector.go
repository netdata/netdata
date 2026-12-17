// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("systemdunits", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10, // gathering systemd units can be a CPU intensive op
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	store := metrix.NewCollectorStore()
	return &Collector{
		Config: Config{
			Timeout:               confopt.Duration(time.Second * 2),
			Include:               []string{"*.service"},
			SkipTransient:         false,
			CollectUnitFiles:      false,
			IncludeUnitFiles:      []string{"*.service"},
			CollectUnitFilesEvery: confopt.Duration(time.Minute * 5),
		},
		store:   store,
		metrics: newMetrics(store),
		client:  newSystemdDBusClient(),
	}
}

type Config struct {
	UpdateEvery           int              `yaml:"update_every,omitempty" json:"update_every"`
	Timeout               confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Include               []string         `yaml:"include,omitempty" json:"include"`
	SkipTransient         bool             `yaml:"skip_transient" json:"skip_transient"`
	CollectUnitFiles      bool             `yaml:"collect_unit_files" json:"collect_unit_files"`
	IncludeUnitFiles      []string         `yaml:"include_unit_files,omitempty" json:"include_unit_files"`
	CollectUnitFilesEvery confopt.Duration `yaml:"collect_unit_files_every,omitempty" json:"collect_unit_files_every"`
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" json:""`

	client systemdClient
	conn   systemdConnection

	systemdVersion int

	hadUnits      bool
	unitTransient map[string]bool
	unitSr        matcher.Matcher

	lastListUnitFilesTime time.Time
	cachedUnitFiles       []dbus.UnitFile

	store   metrix.CollectorStore
	metrics metrics
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %v", err)
	}

	sr, err := c.initUnitSelector()
	if err != nil {
		return fmt.Errorf("init unit selector: %v", err)
	}
	c.unitSr = sr

	c.Debugf("timeout: %s", c.Timeout)
	c.Debugf("units: patterns '%v'", c.Include)
	c.Debugf("unit files: enabled '%v', every '%s', patterns: %v",
		c.CollectUnitFiles, c.CollectUnitFilesEvery, c.IncludeUnitFiles)

	return nil
}

func (c *Collector) Check(ctx context.Context) error {
	return c.collect(ctx, true)
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateYAML() string { return chartTemplateYAML }

func (c *Collector) Collect(ctx context.Context) error {
	return c.collect(ctx, false)
}

func (c *Collector) Cleanup(context.Context) {
	c.closeConnection()
}
