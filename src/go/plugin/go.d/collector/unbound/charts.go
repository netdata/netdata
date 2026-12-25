// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

//go:embed "charts.yaml"
var chartTemplateYAML string

func (c *Collector) initCharts() error {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode Unbound charts: %w", err)
	}
	// Local configuration may override cumulative_stats during Init.
	if !c.Cumulative {
		for _, group := range spec.Groups {
			for i := range group.Charts {
				chart := &group.Charts[i]
				switch chart.Algorithm {
				case "incremental":
					chart.Units = strings.TrimSuffix(chart.Units, "/s")
					chart.Algorithm = ""
				case "percentage-of-incremental-row":
					chart.Algorithm = "percentage-of-absolute-row"
				}
			}
		}
	}

	return c.setCharts([]chartengine.TemplateEntry{{
		ID:               "server",
		ContextNamespace: spec.ContextNamespace,
		Groups:           spec.Groups,
	}})
}

func (c *Collector) setCharts(entries []chartengine.TemplateEntry) error {
	set, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{Entries: entries})
	if err != nil {
		return fmt.Errorf("compile Unbound charts: %w", err)
	}
	c.templates = set
	return nil
}

// Each thread has its own title, family and ID prefix. A static instance label cannot express these.
func threadTemplate(totals charttpl.Group, thread string) chartengine.TemplateEntry {
	group := totals.Clone()
	for i, metric := range group.Metrics {
		group.Metrics[i] = strings.Replace(metric, "total_", thread+"_", 1)
	}
	for i := range group.Charts {
		chart := &group.Charts[i]
		chart.ID = thread + "_" + chart.ID
		chart.Title = "Thread" + strings.TrimPrefix(thread, "thread") + " " + chart.Title
		chart.Family = thread + "_stats"
		// The thread section starts immediately after the 24 original server charts.
		chart.Priority = chartengine.Priority + 24 + i
		for j, dim := range chart.Dimensions {
			chart.Dimensions[j].Selector = strings.Replace(dim.Selector, "total_", thread+"_", 1)
		}
	}
	return chartengine.TemplateEntry{
		ID:               thread,
		ContextNamespace: "thread_unbound",
		Groups:           []charttpl.Group{group},
	}
}
