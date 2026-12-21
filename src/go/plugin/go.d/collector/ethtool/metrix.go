// SPDX-License-Identifier: GPL-3.0-or-later

package ethtool

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// The first report determines which readings the module supports. Keep just the
// field selection, never the values from Check.
type moduleMetrics struct {
	gauge  metrix.SnapshotMeasureSetGauge
	fields []int
}

func newModuleMetrics(meter metrix.SnapshotMeter, first moduleDDM) *moduleMetrics {
	var fields []metrix.MeasureFieldSpec
	var indices []int
	for i, value := range first {
		if value != nil {
			fields = append(fields, metrix.MeasureFieldSpec{
				Name: ddmFieldNames[i],
			})
			indices = append(indices, i)
		}
	}
	return &moduleMetrics{
		gauge:  meter.MeasureSetGauge("module", metrix.WithMeasureSetFields(fields...)),
		fields: indices,
	}
}

func (m *moduleMetrics) write(ddm moduleDDM) {
	// MeasureSet gaps preserve detected charts even if the first poll lacks a reading.
	values := make([]float64, len(m.fields))
	for i, field := range m.fields {
		values[i] = math.NaN()
		if v := ddm[field]; v != nil {
			scaled := *v * 1000
			if !math.IsInf(scaled, 0) {
				values[i] = math.Trunc(scaled)
			}
		}
	}
	m.gauge.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	})
}
