// SPDX-License-Identifier: GPL-3.0-or-later

package fluentd

import "strings"

func (c *Collector) shouldCollect(p pluginData) bool {
	if p.RetryCount == nil && p.BufferQueueLength == nil && p.BufferTotalQueuedSize == nil {
		return false
	}
	return strings.TrimSpace(p.ID) != "" && c.permitPlugin.MatchString(p.ID)
}

func (c *Collector) observePlugins(plugins []pluginData) {
	// Fluentd can generate new object IDs on restart. Reuse gauges only for
	// plugins in the latest response and let the chart engine handle expiry.
	current := make(map[string]*pluginMetrics)
	for _, p := range plugins {
		if !c.shouldCollect(p) {
			continue
		}
		m := c.metrics[p.ID]
		if m == nil {
			m = newPluginMetrics(c.store, p.ID)
		}
		m.observe(p)
		current[p.ID] = m
	}
	c.metrics = current
}
