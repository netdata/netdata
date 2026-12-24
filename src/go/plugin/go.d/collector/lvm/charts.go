// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	_ "embed"
	"fmt"
	"net/url"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

//go:embed "charts.yaml"
var chartTemplateYAML string

// A label-derived ID would merge vg.one with vg_one and a/b_c with a_b/c.
// Give each pool its own template entry and metric prefix, keeping both names as labels.
func (c *Collector) addPools(pools map[poolID]poolUsage) error {
	var added []poolID
	for id := range pools {
		if _, ok := c.pools[id]; !ok {
			added = append(added, id)
		}
	}
	if len(added) == 0 {
		return nil
	}

	entries := c.templates.Entries()
	for _, id := range added {
		entries = append(entries, poolTemplate(c.poolCharts, id))
	}
	set, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile thin pool charts: %w", err)
	}
	for _, id := range added {
		c.pools[id] = newPoolGauge(c.store, id)
	}
	c.templates = set
	return nil
}

func (id poolID) metricPrefix() string {
	return fmt.Sprintf("pool_%x_%x", id.vg, id.lv)
}

func poolTemplate(spec *charttpl.Spec, id poolID) chartengine.TemplateEntry {
	prefix := id.metricPrefix()
	suffix := url.PathEscape(id.vg) + "/" + url.PathEscape(id.lv)
	entry := chartengine.TemplateEntry{
		ID:               prefix,
		ContextNamespace: spec.ContextNamespace,
	}
	for _, group := range spec.Groups {
		g := group.Clone()
		for i, metric := range g.Metrics {
			g.Metrics[i] = prefix + "." + metric
		}
		for i := range g.Charts {
			chart := &g.Charts[i]
			chart.ID = spec.ContextNamespace + "_" + chart.Context + "_" + suffix
			for j, dim := range chart.Dimensions {
				chart.Dimensions[j].Selector = prefix + "." + dim.Selector
			}
		}
		entry.Groups = append(entry.Groups, g)
	}
	return entry
}
