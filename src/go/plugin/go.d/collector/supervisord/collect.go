// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"fmt"
	"maps"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
)

type processCounts struct {
	running, nonRunning int
}

func (c *Collector) collectProcesses(info []processStatus) error {
	counts := make(map[string]processCounts, len(c.groups))
	for _, p := range info {
		group := counts[p.group]
		if isProcRunning(p) {
			group.running++
		} else {
			group.nonRunning++
		}
		counts[p.group] = group
	}

	if !c.sameGroups(counts) {
		if err := c.setGroups(counts); err != nil {
			return err
		}
	}
	var total processCounts
	for name, count := range counts {
		count.observe(c.groups[name].counts)
		total.running += count.running
		total.nonRunning += count.nonRunning
	}
	total.observe(c.summary)
	for _, p := range info {
		c.observeProcess(p)
	}
	return nil
}

func (c *Collector) sameGroups(counts map[string]processCounts) bool {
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

// Group names form part of the chart family. Only a group membership change
// needs new templates. The planner tracks process dimensions within each group.
func (c *Collector) setGroups(counts map[string]processCounts) error {
	entries := []chartengine.TemplateEntry{summaryCharts()}
	groups := make(map[string]groupMetrics, len(counts))
	for _, name := range slices.Sorted(maps.Keys(counts)) {
		// Distinct metric names let the planner route by name without testing
		// every group selector. Encode only the internal selector component.
		prefix := fmt.Sprintf("group_%x", name)
		entries = append(entries, groupCharts(name, prefix))
		metrics, ok := c.groups[name]
		if !ok {
			metrics = newGroupMetrics(c.meter, prefix)
		}
		groups[name] = metrics
	}

	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{Entries: entries})
	if err != nil {
		return fmt.Errorf("compile supervisord charts: %w", err)
	}
	c.groups, c.templates = groups, templates
	return nil
}

// Supervisor's RUNNING state is 20. Starting and stopping processes count as non-running.
func isProcRunning(p processStatus) bool { return p.state == 20 }
