// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

//go:embed "config_schema.json"
var configSchema string

func init() {
	collectorapi.Register("smartctl", collectorapi.Creator{
		JobConfigSchema: configSchema,
		Defaults: collectorapi.Defaults{
			UpdateEvery: 10,
		},
		CreateV2: func() collectorapi.CollectorV2 { return New() },
		Config:   func() any { return &Config{} },
	})
}

func New() *Collector {
	return &Collector{
		Config: Config{
			Timeout:          confopt.Duration(time.Second * 5),
			ScanEvery:        confopt.Duration(time.Minute * 15),
			PollDevicesEvery: confopt.Duration(time.Minute * 5),
			NoCheckPowerMode: "standby",
			DeviceSelector:   "*",
			ConcurrentScans:  0, // Default to sequential
		},
		store:           metrix.NewCollectorStore(),
		now:             time.Now,
		forceScan:       true,
		deviceSr:        matcher.TRUE(),
		attachedDevices: make(map[string]*attachedDevice),
	}
}

type (
	Config struct {
		UpdateEvery      int                 `yaml:"update_every,omitempty" json:"update_every"`
		Timeout          confopt.Duration    `yaml:"timeout,omitempty" json:"timeout"`
		ScanEvery        confopt.Duration    `yaml:"scan_every,omitempty" json:"scan_every"`
		PollDevicesEvery confopt.Duration    `yaml:"poll_devices_every,omitempty" json:"poll_devices_every"`
		NoCheckPowerMode string              `yaml:"no_check_power_mode,omitempty" json:"no_check_power_mode"`
		DeviceSelector   string              `yaml:"device_selector,omitempty" json:"device_selector"`
		ExtraDevices     []ConfigExtraDevice `yaml:"extra_devices,omitempty" json:"extra_devices"`
		ConcurrentScans  int                 `yaml:"concurrent_scans,omitempty" json:"concurrent_scans"`
	}
	ConfigExtraDevice struct {
		Name string `yaml:"name" json:"name"`
		Type string `yaml:"type" json:"type"`
	}
)

type Collector struct {
	collectorapi.Base
	Config `yaml:",inline" data:""`

	store     metrix.CollectorStore
	templates *chartengine.TemplateSet

	exec smartctlCli

	deviceSr matcher.Matcher

	now            func() time.Time
	lastScanTime   time.Time
	forceScan      bool
	scannedDevices map[string]*scanDevice

	lastDevicePollTime time.Time
	forceDevicePoll    bool

	attachedDevices  map[string]*attachedDevice
	templatesChanged bool
}

type attachedDevice struct {
	id        deviceIdentity
	group     charttpl.Group
	metrics   deviceMetrics
	available bool
}

func (c *Collector) Configuration() any {
	return c.Config
}

func (c *Collector) Init(context.Context) error {
	if err := c.validateConfig(); err != nil {
		return fmt.Errorf("config validation: %s", err)
	}

	sr, err := c.initDeviceSelector()
	if err != nil {
		return fmt.Errorf("device selector initialization: %v", err)
	}
	c.deviceSr = sr

	smartctlExec, err := c.initSmartctlCli()
	if err != nil {
		return fmt.Errorf("smartctl exec initialization: %v", err)
	}
	c.exec = smartctlExec

	return nil
}

func (c *Collector) Check(context.Context) error {
	// Detection needs a readable device. Keep the poll for the first scheduled cycle.
	if err := c.collect(); err != nil {
		return err
	}
	for _, dev := range c.attachedDevices {
		if dev.available {
			return nil
		}
	}
	return errors.New("no metrics collected")
}

func (c *Collector) MetricStore() metrix.CollectorStore { return c.store }

func (c *Collector) ChartTemplateSet() *chartengine.TemplateSet { return c.templates }

func (c *Collector) Collect(context.Context) error {
	previous := c.templates
	if err := c.collect(); err != nil {
		return err
	}
	var collected bool
	for _, dev := range c.attachedDevices {
		dev.metrics.write()
		collected = collected || dev.available
	}
	// A changed inventory must reach the planner to retire old charts, even
	// when no remaining disk answered. Otherwise a failed poll backs off.
	if !collected && len(c.scannedDevices) > 0 && (previous == nil || previous == c.templates) {
		return errors.New("no metrics collected")
	}
	return nil
}

func (c *Collector) Cleanup(context.Context) {}
