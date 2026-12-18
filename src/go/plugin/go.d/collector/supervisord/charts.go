// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

func summaryCharts() chartengine.TemplateEntry {
	group := processCountsGroup("summary", "summary", charttpl.Chart{
		ID:      "processes",
		Context: "summary_processes",
	})
	return chartengine.TemplateEntry{
		ID:               "summary",
		ContextNamespace: "supervisord",
		Groups:           []charttpl.Group{group},
	}
}

func processCountsGroup(family, metric string, counts charttpl.Chart) charttpl.Group {
	counts.Title = "Processes"
	counts.Units = "processes"
	counts.Type = "stacked"
	counts.Dimensions = []charttpl.Dimension{
		{Selector: metric + "_running", Name: "running"},
		{Selector: metric + "_non_running", Name: "non-running"},
	}
	return charttpl.Group{
		Family:  family,
		Metrics: []string{metric + "_running", metric + "_non_running"},
		// MeasureSet fields and process names identify dimensions only.
		ChartDefaults: &charttpl.ChartDefaults{LabelPromoted: []string{}},
		Charts:        []charttpl.Chart{counts},
	}
}

func groupCharts(name, prefix string) chartengine.TemplateEntry {
	const priority = chartengine.Priority + 20
	id := "group_" + name + "_processes"
	group := processCountsGroup("group "+name, prefix, charttpl.Chart{
		ID:       id,
		Context:  "processes",
		Priority: priority,
	})
	for _, field := range []struct{ key, title, units string }{
		{"state_code", "State code", "code"},
		{"exit_status", "Exit status", "status"},
		{"uptime", "Uptime", "seconds"},
		{"downtime", "Downtime", "seconds"},
	} {
		metric := prefix + "_process_" + field.key
		group.Metrics = append(group.Metrics, metric)
		group.Charts = append(group.Charts, charttpl.Chart{
			ID:       id + "_" + field.key,
			Context:  "process_" + field.key,
			Title:    field.title,
			Units:    field.units,
			Priority: priority + len(group.Charts),
			Lifecycle: &charttpl.Lifecycle{
				Dimensions: &charttpl.DimensionLifecycle{ExpireAfterCycles: 1},
			},
			Dimensions: []charttpl.Dimension{{Selector: metric, NameFromLabel: "process"}},
		})
	}
	return chartengine.TemplateEntry{
		ID:               prefix,
		ContextNamespace: "supervisord",
		Groups:           []charttpl.Group{group},
	}
}
