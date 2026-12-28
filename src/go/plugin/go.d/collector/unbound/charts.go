// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	_ "embed"
	"maps"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// charts.yaml holds the charts of the totals (the first group) and of the whole server (the second group). Each thread
// gets its own copy of the first group as a native template entry: a static template cannot put the number of a thread
// into the title and the family of its charts.
//
//go:embed "charts.yaml"
var chartTemplateYAML string

// threadPriority puts the charts of threads after all charts of the server.
const threadPriority = chartengine.Priority + 24

// initCharts starts with the charts of the server. Polls add the charts of threads.
func (c *Collector) initCharts() error {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return err
	}
	if !c.Cumulative {
		chartCountsPerPoll(spec.Groups)
	}
	c.charts = spec

	return c.setTemplates([]chartengine.TemplateEntry{{
		ID:               "server",
		ContextNamespace: spec.ContextNamespace,
		Groups:           spec.Groups,
	}})
}

// addThreadCharts adds charts and metrics for the threads that have none. They stay until the job stops. The charts of a
// single thread would repeat the totals, so it gets none.
func (c *Collector) addThreadCharts(threads map[string]map[string]float64) error {
	if len(threads) < 2 {
		return nil
	}

	var entries []chartengine.TemplateEntry
	for _, thread := range slices.Sorted(maps.Keys(threads)) {
		if !c.metrics.hasThread(thread) {
			entries = append(entries, threadTemplate(c.charts.Groups[0], thread))
		}
	}
	if len(entries) == 0 {
		return nil
	}

	if err := c.setTemplates(append(c.templates.Entries(), entries...)); err != nil {
		return err
	}
	for _, entry := range entries {
		c.metrics.addThread(entry.ID)
	}
	return nil
}

func (c *Collector) setTemplates(entries []chartengine.TemplateEntry) error {
	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return err
	}
	c.templates = templates
	return nil
}

// chartCountsPerPoll changes the charts of cumulative counters into charts of counters that each poll resets.
func chartCountsPerPoll(groups []charttpl.Group) {
	for _, group := range groups {
		for i := range group.Charts {
			chart := &group.Charts[i]
			switch chart.Algorithm {
			case "incremental":
				chart.Algorithm = "absolute"
				chart.Units = strings.TrimSuffix(chart.Units, "/s")
			case "percentage-of-incremental-row":
				chart.Algorithm = "percentage-of-absolute-row"
			}
		}
	}
}

// threadTemplate returns the charts of the totals for one thread, such as "thread0".
func threadTemplate(totals charttpl.Group, thread string) chartengine.TemplateEntry {
	group := totals.Clone()
	for i, metric := range group.Metrics {
		group.Metrics[i] = threadMetric(metric, thread)
	}
	for i := range group.Charts {
		chart := &group.Charts[i]
		chart.ID = thread + "_" + chart.ID
		chart.Title = strings.Replace(thread, "thread", "Thread", 1) + " " + chart.Title
		chart.Family = thread + "_stats"
		chart.Priority = threadPriority + i
		for j, dim := range chart.Dimensions {
			chart.Dimensions[j].Selector = threadMetric(dim.Selector, thread)
		}
	}
	return chartengine.TemplateEntry{
		ID:               thread,
		ContextNamespace: "thread_unbound",
		Groups:           []charttpl.Group{group},
	}
}

func threadMetric(totalMetric, thread string) string {
	return thread + strings.TrimPrefix(totalMetric, "total")
}
