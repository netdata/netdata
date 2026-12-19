// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import (
	_ "embed"
	"fmt"
	"maps"
	"net/url"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

//go:embed "charts.yaml"
var chartTemplateYAML string

func (c *Collector) hasDevices(devices map[string]*dmCacheDevice) bool {
	if len(devices) != len(c.metrics) {
		return false
	}
	for name := range devices {
		if c.metrics[name] == nil {
			return false
		}
	}
	return true
}

// Keep one entry per device. A normal instance suffix turns both vg.cache and
// vg_cache into vg_cache, which would carry counters across different devices.
func (c *Collector) setDevices(devices map[string]*dmCacheDevice) error {
	entries := make([]chartengine.TemplateEntry, 0, len(devices))
	metrics := make(map[string]*deviceMetrics, len(devices))
	for _, name := range slices.Sorted(maps.Keys(devices)) {
		// The engine indexes routes by metric name. Give each meter its own
		// selector-safe prefix and keep the original device name as a label.
		prefix := fmt.Sprintf("device_%x", name)
		entries = append(entries, deviceTemplate(c.catalog, prefix, name))
		m := c.metrics[name]
		if m == nil {
			m = newDeviceMetrics(c.store, prefix, name)
		}
		metrics[name] = m
	}

	set, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{Entries: entries})
	if err != nil {
		return fmt.Errorf("compile dmcache charts: %w", err)
	}
	c.metrics, c.templates = metrics, set
	return nil
}

func deviceTemplate(spec *charttpl.Spec, prefix, name string) chartengine.TemplateEntry {
	entry := chartengine.TemplateEntry{ID: prefix, ContextNamespace: spec.ContextNamespace}
	suffix := url.PathEscape(name)
	for _, group := range spec.Groups {
		g := group.Clone()
		for i, metric := range g.Metrics {
			g.Metrics[i] = prefix + "." + metric
		}
		for i := range g.Charts {
			chart := &g.Charts[i]
			chart.ID = spec.ContextNamespace + "_" + chart.Context + "_" + suffix
			for j, dim := range chart.Dimensions {
				chart.Dimensions[j].Selector = prefix + "." + dim.Selector
			}
		}
		entry.Groups = append(entry.Groups, g)
	}
	return entry
}
