// SPDX-License-Identifier: GPL-3.0-or-later

package ethtool

import (
	_ "embed"
	"net/url"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

//go:embed "charts.yaml"
var chartTemplateYAML string

// Bind the template once per configured interface. An instance suffix derived from
// the iface label would merge names such as eth.1 and eth_1 into the same charts.
func moduleTemplate(spec *charttpl.Spec, iface, prefix string) chartengine.TemplateEntry {
	entry := chartengine.TemplateEntry{
		ID:               prefix,
		ContextNamespace: spec.ContextNamespace,
	}
	idPrefix := "iface_" + url.PathEscape(iface) + "_"
	for _, group := range spec.Groups {
		g := group.Clone()
		for i, metric := range g.Metrics {
			g.Metrics[i] = prefix + "." + metric
		}
		for i := range g.Charts {
			chart := &g.Charts[i]
			chart.ID = idPrefix + chart.ID
			for j, dim := range chart.Dimensions {
				chart.Dimensions[j].Selector = prefix + "." + dim.Selector
			}
		}
		entry.Groups = append(entry.Groups, g)
	}
	return entry
}
