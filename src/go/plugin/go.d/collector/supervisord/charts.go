// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// Chart IDs and families contain the group name as Supervisor reports it. Native templates keep it unchanged; a
// static template would sanitize it in chart IDs and could not put it in the family.

const prioSummaryProcesses = chartengine.Priority

const (
	prioGroupProcesses = chartengine.Priority + 20 + iota
	prioGroupProcessStateCode
	prioGroupProcessExitStatus
	prioGroupProcessUptime
	prioGroupProcessDowntime
)

// processReadingCharts are the per-process charts of a group, one for each field of the group's process gauge.
var processReadingCharts = []struct {
	field, title, units string
	priority            int
}{
	{field: "state_code", title: "State code", units: "code", priority: prioGroupProcessStateCode},
	{field: "exit_status", title: "Exit status", units: "status", priority: prioGroupProcessExitStatus},
	{field: "uptime", title: "Uptime", units: "seconds", priority: prioGroupProcessUptime},
	{field: "downtime", title: "Downtime", units: "seconds", priority: prioGroupProcessDowntime},
}

func summaryTemplate() chartengine.TemplateEntry {
	counts := processCountsGroup("summary", summaryMetricPrefix, charttpl.Chart{
		ID:       "processes",
		Context:  "summary_processes",
		Priority: prioSummaryProcesses,
	})
	return chartengine.TemplateEntry{
		ID:               "summary",
		ContextNamespace: "supervisord",
		Groups:           []charttpl.Group{counts},
	}
}

// groupTemplate defines the charts of one process group: its process counts, and a chart for each process reading
// with a dimension for each process.
func groupTemplate(name, metricPrefix string) chartengine.TemplateEntry {
	countsChartID := "group_" + name + "_processes"
	group := processCountsGroup("group "+name, metricPrefix, charttpl.Chart{
		ID:       countsChartID,
		Context:  "processes",
		Priority: prioGroupProcesses,
	})
	for _, reading := range processReadingCharts {
		metric := metricPrefix + "_process_" + reading.field
		group.Metrics = append(group.Metrics, metric)
		group.Charts = append(group.Charts, charttpl.Chart{
			ID:       countsChartID + "_" + reading.field,
			Context:  "process_" + reading.field,
			Title:    reading.title,
			Units:    reading.units,
			Priority: reading.priority,
			// A process missing from a successful poll loses its dimensions at once.
			Lifecycle: &charttpl.Lifecycle{
				Dimensions: &charttpl.DimensionLifecycle{
					ExpireAfterCycles: 1,
				},
			},
			Dimensions: []charttpl.Dimension{{Selector: metric, NameFromLabel: "process"}},
		})
	}
	return chartengine.TemplateEntry{
		ID:               metricPrefix,
		ContextNamespace: "supervisord",
		Groups:           []charttpl.Group{group},
	}
}

// processCountsGroup returns a chart group with one chart of running and non-running processes.
func processCountsGroup(family, metricPrefix string, chart charttpl.Chart) charttpl.Group {
	running, nonRunning := metricPrefix+"_running", metricPrefix+"_non_running"
	chart.Title = "Processes"
	chart.Units = "processes"
	chart.Type = "stacked"
	chart.Dimensions = []charttpl.Dimension{
		{Selector: running, Name: "running"},
		{Selector: nonRunning, Name: "non-running"},
	}
	return charttpl.Group{
		Family:  family,
		Metrics: []string{running, nonRunning},
		// The measure set field and the process label name dimensions; they are not chart labels.
		ChartDefaults: &charttpl.ChartDefaults{
			LabelPromoted: []string{},
		},
		Charts: []charttpl.Chart{chart},
	}
}
