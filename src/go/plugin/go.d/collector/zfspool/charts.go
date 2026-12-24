// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	_ "embed"
	"net/url"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// charts.yaml holds the charts of one pool (the first group) and of one vdev (the second group). Each pool and vdev
// gets its own copy as a native template entry: a static template would put its name into chart IDs with dots and
// spaces replaced by underscores, so tank.one and tank_one would share charts and add up their readings.
//
//go:embed "charts.yaml"
var chartTemplateYAML string

func poolTemplate(charts *charttpl.Spec, metricPrefix, name string) chartengine.TemplateEntry {
	return instanceTemplate(charts.ContextNamespace, charts.Groups[0], metricPrefix, "zfspool_"+chartIDName(name))
}

func vdevTemplate(charts *charttpl.Spec, metricPrefix, path string) chartengine.TemplateEntry {
	return instanceTemplate(charts.ContextNamespace, charts.Groups[1], metricPrefix, "vdev_"+chartIDName(path))
}

// instanceTemplate returns the charts of one pool or vdev: the group with every metric under metricPrefix and every
// chart ID after chartIDPrefix.
func instanceTemplate(
	namespace string,
	group charttpl.Group,
	metricPrefix, chartIDPrefix string,
) chartengine.TemplateEntry {
	g := group.Clone()
	for i, metric := range g.Metrics {
		g.Metrics[i] = metricPrefix + "." + metric
	}
	for i := range g.Charts {
		chart := &g.Charts[i]
		chart.ID = chartIDPrefix + "_" + chart.ID
		for j, dim := range chart.Dimensions {
			chart.Dimensions[j].Selector = metricPrefix + "." + dim.Selector
		}
	}
	return chartengine.TemplateEntry{
		ID:               metricPrefix,
		ContextNamespace: namespace,
		Groups:           []charttpl.Group{g},
	}
}

// chartIDName escapes a pool name or a vdev path for a chart ID, except the slashes of the path.
func chartIDName(name string) string {
	return strings.ReplaceAll(url.PathEscape(name), "%2F", "/")
}
