// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// The job configuration fixes the templates and instruments. Result rows only
// determine which instances have observations in this cycle.
func (c *Collector) prepareQueries() error {
	c.queries = nil
	if c.FunctionOnly {
		set, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{})
		c.templates = set
		return err
	}

	meter := c.store.Write().SnapshotMeter("")
	addQuery := func(id, statement, description string) int {
		timing := meter.WithLabels(
			metrix.Label{
				Key:   "driver",
				Value: c.Driver,
			},
			metrix.Label{
				Key:   "query_id",
				Value: id,
			},
		).Gauge("query_duration")
		c.queries = append(c.queries, preparedQuery{
			statement:   statement,
			description: description,
			timing:      timing,
		})
		return len(c.queries) - 1
	}

	refs := make(map[string]int, len(c.Queries))
	for _, q := range c.Queries {
		refs[q.ID] = addQuery(q.ID, q.Query, fmt.Sprintf("query %q failed", q.ID))
	}

	var groups []charttpl.Group
	for i, m := range c.Metrics {
		index := refs[m.QueryRef]
		if strings.TrimSpace(m.QueryRef) == "" {
			index = addQuery(m.ID, m.Query, fmt.Sprintf("metrics[%d] (%q) query failed", i+1, m.ID))
		}
		block, group := c.prepareBlock(meter, i, m)
		q := &c.queries[index]
		q.blocks = append(q.blocks, block)
		groups = append(groups, group)
	}
	groups = append(groups, queryTimingGroup(c.Driver))
	set, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: []chartengine.TemplateEntry{{
			ID:               "sql",
			ContextNamespace: "sql",
			Groups:           groups,
		}},
	})
	if err != nil {
		return fmt.Errorf("prepare SQL charts: %w", err)
	}
	c.templates = set
	return nil
}

// An underscore separates the block, context and instance suffix. Escape it
// inside components so a context prefix cannot consume another chart's rows.
var chartIDPart = strings.NewReplacer("-", "--", "_", "-u", ".", "-d", " ", "-s", "'", "-q", "\\", "-b")

func (c *Collector) prepareBlock(
	meter metrix.SnapshotMeter,
	index int,
	m ConfigMetricBlock,
) (*metricBlock, charttpl.Group) {
	block := &metricBlock{
		meter:  meter,
		groups: make(map[string]*rowGroup),
	}
	if strings.EqualFold(strings.TrimSpace(m.Mode), "kv") {
		block.kv = m.KVMode
	}

	static := map[string]string{"driver": c.Driver}
	maps.Copy(static, c.StaticLabels)
	delete(static, "")
	var keys []string
	for _, l := range m.LabelsFromRow {
		delete(static, l.Name)
		// Later labels with the same name override earlier ones.
		if i := slices.Index(keys, l.Name); i >= 0 {
			block.rowLabels[i] = l
			continue
		}
		keys = append(keys, l.Name)
		block.rowLabels = append(block.rowLabels, l)
	}
	promoted := slices.Sorted(maps.Keys(static))
	for _, k := range promoted {
		block.static = append(block.static, metrix.Label{
			Key:   k,
			Value: static[k],
		})
	}
	// Nil promotes all labels, including the synthetic measure_field.
	if promoted == nil {
		promoted = []string{}
	}

	// Generate selector-safe internal names independently of user-provided
	// identifiers. The configured dimension names appear verbatim on the chart.
	name := fmt.Sprintf("block_%d", index)
	var fields []metrix.MeasureFieldSpec
	var group charttpl.Group
	for _, ch := range m.Charts {
		chart := charttpl.Chart{
			ID:            c.Driver + "_metric_" + chartIDPart.Replace(m.ID) + "_" + chartIDPart.Replace(ch.Context),
			Context:       c.Driver + "_" + ch.Context,
			Title:         ch.Title,
			Family:        ch.Family,
			Units:         ch.Units,
			LabelPromoted: promoted,
			// A missing SQL row does not establish that the instance is gone.
			Lifecycle: &charttpl.Lifecycle{
				ExpireAfterCycles: new(0),
			},
		}
		if len(keys) > 0 {
			chart.Instances = &charttpl.Instances{
				ByLabels: keys,
			}
		}
		switch ch.Type {
		case "area", "stacked", "heatmap":
			chart.Type = ch.Type
		}
		if chartengine.Algorithm(ch.Algorithm).Valid() {
			chart.Algorithm = ch.Algorithm
		}
		for _, dim := range ch.Dims {
			field := fmt.Sprintf("d%d", len(fields))
			selector := name + "_" + field
			fields = append(fields, metrix.MeasureFieldSpec{
				Name: field,
			})
			block.dims = append(block.dims, dim)
			group.Metrics = append(group.Metrics, selector)
			chart.Dimensions = append(chart.Dimensions, charttpl.Dimension{
				Selector: selector,
				Name:     dim.Name,
			})
		}
		group.Charts = append(group.Charts, chart)
	}

	// A SQL job can itself label results "measure_field". In that case the
	// flattened field label would overwrite user data, so use scalar gauges.
	if slices.Contains(keys, metrix.MeasureSetFieldLabel) || slices.Contains(promoted, metrix.MeasureSetFieldLabel) {
		for _, metric := range group.Metrics {
			block.scalars = append(block.scalars, meter.Gauge(metric))
		}
	} else if len(fields) > 0 {
		block.values = meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(fields...))
	}
	return block, group
}

func queryTimingGroup(driver string) charttpl.Group {
	return charttpl.Group{
		Family:  "Query/Timings",
		Metrics: []string{"query_duration"},
		Charts: []charttpl.Chart{{
			ID:       driver + "_query_time",
			Context:  driver + "_query_time",
			Title:    "SQL query execution time",
			Units:    "ms",
			Priority: chartengine.Priority + 1,
			Instances: &charttpl.Instances{
				ByLabels: []string{"query_id"},
			},
			Dimensions: []charttpl.Dimension{{Selector: "query_duration", Name: "duration"}},
		}},
	}
}
