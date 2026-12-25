// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import (
	_ "embed"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

//go:embed "charts.yaml"
var chartTemplateYAML string

// Give each sensor a template entry. Deriving chart IDs from labels would merge
// virtual sensors such as 28-lab.1 and 28-lab_1 under the same sensor_id.
func (c *Collector) addSensors(readings map[string]float64) error {
	var added []string
	for id := range readings {
		if _, ok := c.sensors[id]; !ok {
			added = append(added, id)
		}
	}
	if len(added) == 0 {
		return nil
	}

	entries := c.templates.Entries()
	for _, id := range added {
		entries = append(entries, sensorTemplate(c.sensorCharts, id))
	}
	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile sensor charts: %w", err)
	}

	for _, id := range added {
		meter := c.store.Write().SnapshotMeter(sensorMetricPrefix(id)).WithLabels(
			metrix.Label{
				Key:   "sensor_id",
				Value: id,
			},
			metrix.Label{
				Key:   "dimension",
				Value: sensorChartID(id),
			},
		)
		c.sensors[id] = meter.MeasureSetGauge("sensor", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "temperature",
			},
		))
	}
	c.templates = templates
	return nil
}

// The planner routes by metric name. Hex keeps arbitrary directory names distinct and valid.
func sensorMetricPrefix(id string) string { return fmt.Sprintf("sensor_%x", id) }

// V1 used the same ID for the chart and its unnamed dimension. The Agent uses that ID as the dimension name.
func sensorChartID(id string) string { return "w1sensor_" + id + "_temperature" }

func sensorTemplate(spec *charttpl.Spec, id string) chartengine.TemplateEntry {
	prefix := sensorMetricPrefix(id)
	group := spec.Groups[0].Clone()
	group.Metrics[0] = prefix + "." + group.Metrics[0]
	chart := &group.Charts[0]
	chart.ID = sensorChartID(id)
	chart.Dimensions[0].Selector = prefix + "." + chart.Dimensions[0].Selector
	return chartengine.TemplateEntry{
		ID:               prefix,
		ContextNamespace: spec.ContextNamespace,
		Groups:           []charttpl.Group{group},
	}
}
