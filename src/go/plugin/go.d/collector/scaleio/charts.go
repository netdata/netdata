// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	_ "embed"
	"fmt"
	"maps"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

// charts.yaml holds the charts of the system, of one storage pool (family pool) and of one SDC (family sdc). Each pool
// and SDC gets its own copy as a native template entry: a static template cannot put the name of an instance into the
// chart family, or its ID into the names of chart variables.
//
//go:embed "charts.yaml"
var chartTemplateYAML string

// Scopes start the chart IDs, variable names and metric names of an instance.
const (
	poolScope = "storage_pool"
	sdcScope  = "sdc"
)

type chartGroups struct {
	namespace string
	system    []charttpl.Group
	pool      charttpl.Group
	sdc       charttpl.Group
}

func loadChartGroups() (chartGroups, error) {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return chartGroups{}, err
	}
	groups := chartGroups{
		namespace: spec.ContextNamespace,
	}
	for _, group := range spec.Groups {
		switch group.Family {
		case "pool":
			groups.pool = group
		case "sdc":
			groups.sdc = group
		default:
			groups.system = append(groups.system, group)
		}
	}
	return groups, nil
}

// initCharts starts with the system charts. Discovery adds the charts of pools and SDCs.
func (c *Collector) initCharts() error {
	groups, err := loadChartGroups()
	if err != nil {
		return err
	}
	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: []chartengine.TemplateEntry{{
			ID:               "system",
			ContextNamespace: groups.namespace,
			Groups:           groups.system,
		}},
	})
	if err != nil {
		return err
	}
	c.charts, c.templates = groups, templates
	return nil
}

// addInstanceCharts adds charts and instruments for the pools and SDCs that have none. An instance keeps them, and the
// chart family with its first name or address, until the job stops.
func (c *Collector) addInstanceCharts() error {
	var entries []chartengine.TemplateEntry
	newPools := make(map[string]poolMetrics)
	newSDCs := make(map[string]metrix.SnapshotMeasureSetGauge)
	for id, pool := range c.inventory.pools {
		if _, ok := c.metrics.pools[id]; !ok {
			entries = append(entries, c.charts.poolTemplate(pool))
			newPools[id] = newPoolMetrics(c.metrics.meter, instanceMetricPrefix(poolScope, id))
		}
	}
	for id, sdc := range c.inventory.sdcs {
		if _, ok := c.metrics.sdcs[id]; !ok {
			entries = append(entries, c.charts.sdcTemplate(sdc))
			newSDCs[id] = newSDCGauge(c.metrics.meter, instanceMetricPrefix(sdcScope, id))
		}
	}
	if len(entries) == 0 {
		return nil
	}

	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: append(c.templates.Entries(), entries...),
	})
	if err != nil {
		return fmt.Errorf("compile instance charts: %w", err)
	}
	c.templates = templates
	maps.Copy(c.metrics.pools, newPools)
	maps.Copy(c.metrics.sdcs, newSDCs)
	return nil
}

func (g chartGroups) poolTemplate(pool client.StoragePool) chartengine.TemplateEntry {
	return instanceTemplate(g.namespace, g.pool, poolScope, pool.ID, pool.Name)
}

func (g chartGroups) sdcTemplate(sdc client.SDC) chartengine.TemplateEntry {
	return instanceTemplate(g.namespace, g.sdc, sdcScope, sdc.ID, sdc.IP)
}

// instanceTemplate returns a copy of group for one instance: its name in the family, and its ID in the chart IDs, the
// variable names and the metric names.
func instanceTemplate(namespace string, group charttpl.Group, scope, id, name string) chartengine.TemplateEntry {
	idPrefix := scope + "_" + id + "_"
	metricPrefix := instanceMetricPrefix(scope, id)

	group = group.Clone()
	group.Family += " " + name
	for i, metric := range group.Metrics {
		group.Metrics[i] = metricPrefix + "_" + metric
	}
	for i := range group.Charts {
		chart := &group.Charts[i]
		chart.ID = idPrefix + chart.ID
		for j := range chart.Dimensions {
			dim := &chart.Dimensions[j]
			dim.Selector = metricPrefix + "_" + dim.Selector
		}
		for j := range chart.Variables {
			variable := &chart.Variables[j]
			variable.Name = idPrefix + variable.Name
			variable.Selector = metricPrefix + "_" + variable.Selector
		}
	}
	return chartengine.TemplateEntry{
		ID:               metricPrefix,
		ContextNamespace: namespace,
		Groups:           []charttpl.Group{group},
	}
}

// instanceMetricPrefix hex-encodes the ID, which makes a valid and distinct metric name of any ID.
func instanceMetricPrefix(scope, id string) string { return fmt.Sprintf("%s_%x", scope, id) }
