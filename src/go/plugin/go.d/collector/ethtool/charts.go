// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ethtool

import (
	_ "embed"
	"net/url"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// charts.yaml holds the charts of one module. Each configured interface gets its own copy as a native template entry:
// a static template would put the interface name into chart IDs with dots replaced by underscores, so eth.1 and eth_1
// would share charts and mix their readings.
//
//go:embed "charts.yaml"
var chartTemplateYAML string

// moduleTemplate returns the charts of one interface's module: the groups of spec with every metric under
// metricPrefix and every chart ID starting with iface_<escaped interface name>_.
func moduleTemplate(spec *charttpl.Spec, iface, metricPrefix string) chartengine.TemplateEntry {
	entry := chartengine.TemplateEntry{
		ID:               metricPrefix,
		ContextNamespace: spec.ContextNamespace,
	}
	chartIDPrefix := "iface_" + url.PathEscape(iface) + "_"
	for _, group := range spec.Groups {
		g := group.Clone()
		for i, metric := range g.Metrics {
			g.Metrics[i] = metricPrefix + "." + metric
		}
		for i := range g.Charts {
			chart := &g.Charts[i]
			chart.ID = chartIDPrefix + chart.ID
			for j, dim := range chart.Dimensions {
				chart.Dimensions[j].Selector = metricPrefix + "." + dim.Selector
			}
		}
		entry.Groups = append(entry.Groups, g)
	}
	return entry
}
