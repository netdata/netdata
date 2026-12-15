// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smartctl/internal/disks"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smartctl/smartctlfunc"
)

//go:embed "config_schema.json"
var configSchema string

const defaultUpdateEvery = 10

func init() {
	collectorapi.Register("smartctl", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: defaultUpdateEvery,
		},
		CreateV2:        func() collectorapi.CollectorV2 { return New() },
		Config:          func() any { return &Config{} },
		SharedFunctions: smartctlMethods,
		MethodHandler:   smartctlFunctionHandler,
	})
}

func New() *Collector {
	c := &Collector{
		Config: Config{
			Timeout:          confopt.Duration(time.Second * 5),
			ScanEvery:        confopt.Duration(time.Minute * 15),
			PollDevicesEvery: confopt.Duration(time.Minute * 5),
			NoCheckPowerMode: "standby",
			DeviceSelector:   "*",
		},
		store:           metrix.NewCollectorStore(),
		now:             time.Now,
		forceScan:       true,
		deviceSr:        matcher.TRUE(),
		attachedDevices: make(map[string]*attachedDevice),
		reports:         make(map[string]*deviceReport),
	}
	c.funcRouter = smartctlfunc.NewRouter(functionDeps{
		snapshot: &c.snapshot,
	})
	return c
}

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" data:""`

	store     metrix.CollectorStore
	templates *chartengine.TemplateSet

	exec     smartctlCli
	deviceSr matcher.Matcher
	now      func() time.Time

	forceScan      bool
	lastScanTime   time.Time
	scannedDevices map[string]*scanDevice // by scanDevice.key()

	forceDevicePoll    bool
	lastDevicePollTime time.Time

	attachedDevices  map[string]*attachedDevice // by scanDevice.key()
	templatesChanged bool

	reports    map[string]*deviceReport // by scanDevice.key()
	snapshot   atomic.Pointer[disks.Snapshot]
	funcRouter funcapi.MethodHandler
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %w", err)
	}

	sr, err := c.initDeviceSelector()
	if err != nil {
		return fmt.Errorf("device selector initialization: %w", err)
	}
	c.deviceSr = sr

	smartctlExec, err := c.initSmartctlCli()
	if err != nil {
		return fmt.Errorf("smartctl exec initialization: %w", err)
	}
	c.exec = smartctlExec

	return nil
}

func (c *Collector) Check(context.Context) error {
	// Detection needs a readable device. Keep the poll for the first scheduled cycle.
	if err := c.collect(); err != nil {
		return err
	}
	if !c.hasAvailableDevice() {
		return errors.New("no metrics collected")
	}
	return nil
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Collect(context.Context) error {
	previous := c.templates
	if err := c.collect(); err != nil {
		return err
	}
	for _, dev := range c.attachedDevices {
		dev.metrics.write()
	}
	// A changed inventory must reach the planner to retire old charts, even
	// when no remaining disk answered. Otherwise a failed poll backs off.
	templatesReplaced := previous != nil && previous != c.templates
	if !c.hasAvailableDevice() && !templatesReplaced {
		return errors.New("no metrics collected")
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
