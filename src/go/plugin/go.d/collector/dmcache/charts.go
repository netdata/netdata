// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import (
	_ "embed"
	"net/url"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// charts.yaml holds the charts of one device. Each device gets its own copy as a native template entry: a static
// template would put the device name into chart IDs with dots replaced by underscores, so vg.cache and vg_cache would
// share charts and mix their counters.
//
//go:embed "charts.yaml"
var chartTemplateYAML string

// deviceTemplate returns the charts of one device: the groups of spec with every metric under metricPrefix and every
// chart ID ending with the escaped device name.
func deviceTemplate(spec *charttpl.Spec, name, metricPrefix string) chartengine.TemplateEntry {
	entry := chartengine.TemplateEntry{
		ID:               metricPrefix,
		ContextNamespace: spec.ContextNamespace,
	}
	chartIDSuffix := url.PathEscape(name)
	for _, group := range spec.Groups {
		g := group.Clone()
		for i, metric := range g.Metrics {
			g.Metrics[i] = metricPrefix + "." + metric
		}
		for i := range g.Charts {
			chart := &g.Charts[i]
			chart.ID = spec.ContextNamespace + "_" + chart.Context + "_" + chartIDSuffix
			for j, dim := range chart.Dimensions {
				chart.Dimensions[j].Selector = metricPrefix + "." + dim.Selector
			}
		}
		entry.Groups = append(entry.Groups, g)
	}
	return entry
}
