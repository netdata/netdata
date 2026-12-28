// SPDX-License-Identifier: GPL-3.0-or-later

package fluentd

import (
	"context"
	"slices"
	"strings"
)

// check succeeds when Fluentd reports a plugin that can have a dimension.
func (c *Collector) check(ctx context.Context) error {
	plugins, err := c.fetchPlugins(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(plugins, c.shouldCollect) {
		return publicError(errNoPluginMetrics)
	}
	return nil
}

func (c *Collector) collect(ctx context.Context) error {
	plugins, err := c.fetchPlugins(ctx)
	if err != nil {
		return err
	}
	c.observePlugins(plugins)

	return nil
}

// observePlugins keeps instruments only for the plugins in the current response, because the generated IDs of plugins
// without an @id can change when Fluentd restarts.
func (c *Collector) observePlugins(plugins []pluginStats) {
	current := make(map[string]*pluginMetrics)
	for _, stats := range plugins {
		if !c.shouldCollect(stats) {
			continue
		}
		mx, ok := c.plugins[stats.ID]
		if !ok {
			mx = newPluginMetrics(c.meter, stats.ID)
		}
		mx.observe(stats)
		current[stats.ID] = mx
	}
	c.plugins = current
}

func (c *Collector) shouldCollect(stats pluginStats) bool {
	return stats.hasMetrics() && strings.TrimSpace(stats.ID) != "" && c.permitPlugin.MatchString(stats.ID)
}
