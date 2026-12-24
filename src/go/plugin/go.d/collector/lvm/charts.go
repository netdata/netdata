// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	_ "embed"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// charts.yaml holds the charts of one thin pool. Each pool gets its own copy as a native template entry: a static
// template would put both names into chart IDs joined by an underscore and with dots replaced by underscores, so
// vg/pool.1 and vg/pool_1, or a/b_c and a_b/c, would share charts and add up their percentages.
//
//go:embed "charts.yaml"
var chartTemplateYAML string

// metricPrefix returns the prefix of the pool's metric names. The planner routes series by metric name. Hex-encoding
// both names keeps metric names valid and distinct for every pool.
func (id poolID) metricPrefix() string { return fmt.Sprintf("pool_%x_%x", id.vg, id.lv) }

// poolTemplate returns the charts of one pool: the groups of spec with every metric under the pool's prefix and every
// chart ID ending with <volume group>/<pool>. LVM does not allow a slash in names.
func poolTemplate(spec *charttpl.Spec, id poolID) chartengine.TemplateEntry {
	metricPrefix := id.metricPrefix()
	entry := chartengine.TemplateEntry{
		ID:               metricPrefix,
		ContextNamespace: spec.ContextNamespace,
	}
	for _, group := range spec.Groups {
		g := group.Clone()
		for i, metric := range g.Metrics {
			g.Metrics[i] = metricPrefix + "." + metric
		}
		for i := range g.Charts {
			chart := &g.Charts[i]
			chart.ID = spec.ContextNamespace + "_" + chart.Context + "_" + id.vg + "/" + id.lv
			for j, dim := range chart.Dimensions {
				chart.Dimensions[j].Selector = metricPrefix + "." + dim.Selector
			}
		}
		entry.Groups = append(entry.Groups, g)
	}
	return entry
}
