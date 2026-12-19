// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
)

// queryDevices runs dmsetup and returns the cache devices it reports, by name. A running dmsetup cannot be canceled,
// so the context is checked before and after it.
func (c *Collector) queryDevices(ctx context.Context) (map[string]*cacheDevice, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	output, err := c.dmsetup.cacheStatus()
	if err != nil {
		return nil, fmt.Errorf("dmsetup cache status: %w", err)
	}
	devices, err := parseCacheStatus(output)
	if err != nil {
		return nil, fmt.Errorf("parse dmsetup cache status: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return devices, nil
}

// collectDevices writes the readings of every reported device. A report without devices is not an error: it removes
// the charts of the last device.
func (c *Collector) collectDevices(devices map[string]*cacheDevice) error {
	if !c.hasDevices(devices) {
		if err := c.setDevices(slices.Sorted(maps.Keys(devices))); err != nil {
			return err
		}
	}
	for name, dev := range devices {
		m := c.metrics[name]
		if dev.state != "" && dev.state != m.lastState {
			c.logStateChange(name, m.lastState, dev.state)
			m.lastState = dev.state
		}
		m.write(dev)
	}
	return nil
}

// logStateChange logs a change of a device's state: a warning for any state but read-write, information for a return
// to it. A device that leaves the poll starts again with no state.
func (c *Collector) logStateChange(name string, prev, state cacheState) {
	switch {
	case state != stateReadWrite:
		c.Warningf("device %q: cache state is %q", name, state)
	case prev != "":
		c.Infof("device %q: cache state is %q", name, state)
	}
}

// hasDevices reports whether the charted devices are exactly the devices of this poll.
func (c *Collector) hasDevices(devices map[string]*cacheDevice) bool {
	if len(devices) != len(c.metrics) {
		return false
	}
	for name := range devices {
		if _, ok := c.metrics[name]; !ok {
			return false
		}
	}
	return true
}

// setDevices replaces the template set with one entry for each device, and keeps the instruments of the devices that
// remain.
func (c *Collector) setDevices(names []string) error {
	entries := make([]chartengine.TemplateEntry, 0, len(names))
	metrics := make(map[string]*deviceMetrics, len(names))
	for _, name := range names {
		// The planner routes series by metric name. Hex-encoding the device name keeps metric names valid and
		// distinct for every device name (vg.cache and vg_cache).
		metricPrefix := fmt.Sprintf("device_%x", name)
		entries = append(entries, deviceTemplate(c.deviceCharts, name, metricPrefix))
		m, ok := c.metrics[name]
		if !ok {
			m = newDeviceMetrics(c.store, metricPrefix, name)
		}
		metrics[name] = m
	}

	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile device charts: %w", err)
	}
	c.metrics, c.templates = metrics, templates
	return nil
}
