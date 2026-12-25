// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"fmt"
	"maps"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
)

func (c *Collector) collectProcesses(processes []processStatus) error {
	counts := countByGroup(processes)
	if !c.hasGroups(counts) {
		if err := c.setGroups(slices.Sorted(maps.Keys(counts))); err != nil {
			return err
		}
	}
	c.writeProcessCounts(counts)
	for _, p := range processes {
		c.writeProcess(p)
	}
	return nil
}

// hasGroups reports whether the charted groups are exactly the groups of this poll.
func (c *Collector) hasGroups(counts map[string]processCounts) bool {
	if len(counts) != len(c.groups) {
		return false
	}
	for name := range counts {
		if _, ok := c.groups[name]; !ok {
			return false
		}
	}
	return true
}

// setGroups replaces the template set with the summary and one entry for each group, and keeps the instruments of
// the groups that remain. The group name is part of the chart family, so only a change of groups needs new
// templates: the per-process dimensions of a group follow its series.
func (c *Collector) setGroups(names []string) error {
	entries := []chartengine.TemplateEntry{summaryTemplate()}
	groups := make(map[string]groupMetrics, len(names))
	for _, name := range names {
		// The planner routes series by metric name. Hex-encoding the group name keeps metric names valid and
		// distinct for every group name (app.one and app_one).
		metricPrefix := fmt.Sprintf("group_%x", name)
		entries = append(entries, groupTemplate(name, metricPrefix))
		metrics, ok := c.groups[name]
		if !ok {
			metrics = newGroupMetrics(c.meter, metricPrefix)
		}
		groups[name] = metrics
	}

	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile supervisord charts: %w", err)
	}
	c.groups, c.templates = groups, templates
	return nil
}
