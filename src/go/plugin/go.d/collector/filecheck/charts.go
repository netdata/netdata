// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	_ "embed"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

//go:embed "charts.yaml"
var chartTemplateYAML string

// An instance suffix made from the path would merge e.g. app.log and app_log.
// Give each path its own metric namespace and bounded chart IDs while retaining
// the original path as the chart label.
func pathTemplate(namespace string, group charttpl.Group, prefix, digest string) chartengine.TemplateEntry {
	g := group.Clone()
	for i, metric := range g.Metrics {
		g.Metrics[i] = prefix + "." + metric
	}
	for i := range g.Charts {
		chart := &g.Charts[i]
		chart.ID = namespace + "_" + chart.Context + "_" + digest
		for j, dim := range chart.Dimensions {
			chart.Dimensions[j].Selector = prefix + "." + dim.Selector
		}
	}
	return chartengine.TemplateEntry{
		ID:               prefix,
		ContextNamespace: namespace,
		Groups:           []charttpl.Group{g},
	}
}
