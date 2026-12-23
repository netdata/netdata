// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

//go:embed "charts.yaml"
var chartTemplateYAML string

func (c *Collector) initCharts() error {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode ScaleIO charts: %w", err)
	}
	system := chartengine.TemplateEntry{
		ID:               "system",
		ContextNamespace: spec.ContextNamespace,
	}
	for _, group := range spec.Groups {
		switch group.Family {
		case "pool":
			c.poolCharts = group
		case "sdc":
			c.sdcCharts = group
		default:
			system.Groups = append(system.Groups, group)
		}
	}
	c.templates, err = chartengine.NewTemplateSet(
		chartengine.TemplateSetSpec{
			Entries: []chartengine.TemplateEntry{system},
		},
	)
	return err
}

// The first discovery of an ID fixes its chart family for the lifetime of the job.
// Later discoveries refresh readings and thresholds without rebuilding existing charts.
func (c *Collector) addInstanceCharts() error {
	var added []chartengine.TemplateEntry
	for id, pool := range c.discovered.pools {
		if _, ok := c.pools[id]; !ok {
			added = append(added, instanceTemplate(c.poolCharts, "storage_pool", id, pool.Name))
		}
	}
	for id, sdc := range c.discovered.sdcs {
		if _, ok := c.sdcs[id]; !ok {
			added = append(added, instanceTemplate(c.sdcCharts, "sdc", id, sdc.SdcIp))
		}
	}
	if len(added) == 0 {
		return nil
	}

	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: append(c.templates.Entries(), added...),
	})
	if err != nil {
		return fmt.Errorf("compile ScaleIO instance charts: %w", err)
	}
	c.templates = templates

	meter := c.store.Write().SnapshotMeter("")
	for id := range c.discovered.pools {
		if _, ok := c.pools[id]; !ok {
			c.pools[id] = newPoolMetrics(meter, metricPrefix("storage_pool", id))
		}
	}
	for id := range c.discovered.sdcs {
		if _, ok := c.sdcs[id]; !ok {
			c.sdcs[id] = meter.MeasureSetGauge(metricPrefix("sdc", id), metrix.WithMeasureSetFields(sdcFields...))
		}
	}
	return nil
}

// Use exact metric names for routing. Only internal selectors encode the ID.
func metricPrefix(scope, id string) string { return fmt.Sprintf("%s_%x", scope, id) }

// Native entries keep the instance name in the family and the ID in chart and variable names.
func instanceTemplate(group charttpl.Group, scope, id, name string) chartengine.TemplateEntry {
	prefix := metricPrefix(scope, id)
	wirePrefix := scope + "_" + id + "_"
	g := group.Clone()
	g.Family += " " + name
	for i, metric := range g.Metrics {
		g.Metrics[i] = prefix + "_" + metric
	}
	for i := range g.Charts {
		chart := &g.Charts[i]
		chart.ID = wirePrefix + strings.TrimPrefix(chart.Context, scope+"_")
		for j, dim := range chart.Dimensions {
			chart.Dimensions[j].Selector = prefix + "_" + dim.Selector
		}
		for j, v := range chart.Variables {
			chart.Variables[j].Name = wirePrefix + v.Name
			chart.Variables[j].Selector = prefix + "_" + v.Selector
		}
	}
	return chartengine.TemplateEntry{
		ID:               prefix,
		ContextNamespace: "scaleio",
		Groups:           []charttpl.Group{g},
	}
}
