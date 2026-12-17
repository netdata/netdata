// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import (
	_ "embed"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

//go:embed "charts.yaml"
var chartTemplateYAML string

// Each chart keeps the model reported when it first appeared. A sleeping disk
// may acquire its temperature chart long after its status chart.
type diskCharts struct {
	statusLabels      []metrix.LabelSet
	temperatureLabels []metrix.LabelSet
}

func (c *Collector) trackDisk(id, model string, hasTemperature bool) {
	charts := c.disks[id]
	if charts == nil {
		charts = &diskCharts{
			statusLabels: c.metrics.diskLabels(id, model),
		}
		c.disks[id] = charts
	}
	if hasTemperature && charts.temperatureLabels == nil {
		charts.temperatureLabels = c.metrics.diskLabels(id, model)
	}
}

func (m *diskMetrics) diskLabels(id, model string) []metrix.LabelSet {
	labels := m.meter.LabelSet(
		metrix.Label{
			Key:   "disk_id",
			Value: id,
		},
		metrix.Label{
			Key:   "model",
			Value: model,
		},
	)
	return []metrix.LabelSet{labels}
}
