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
		c.devices[name].write(dev)
	}
	return nil
}

// hasDevices reports whether the charted devices are exactly the devices of this poll.
func (c *Collector) hasDevices(devices map[string]*cacheDevice) bool {
	if len(devices) != len(c.devices) {
		return false
	}
	for name := range devices {
		if _, ok := c.devices[name]; !ok {
			return false
		}
	}
	return true
}

// setDevices replaces the template set with one entry for each device, and keeps the instruments of the devices that
// remain.
func (c *Collector) setDevices(names []string) error {
	entries := make([]chartengine.TemplateEntry, 0, len(names))
	devices := make(map[string]*deviceMetrics, len(names))
	for _, name := range names {
		// The planner routes series by metric name. Hex-encoding the device name keeps metric names valid and
		// distinct for every device name (vg.cache and vg_cache).
		metricPrefix := fmt.Sprintf("device_%x", name)
		entries = append(entries, deviceTemplate(c.deviceCharts, name, metricPrefix))
		metrics, ok := c.devices[name]
		if !ok {
			metrics = newDeviceMetrics(c.store, metricPrefix, name)
		}
		devices[name] = metrics
	}

	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile device charts: %w", err)
	}
	c.devices, c.templates = devices, templates
	return nil
}
