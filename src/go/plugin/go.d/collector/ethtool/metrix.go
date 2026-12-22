// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ethtool

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// moduleMetrics holds the instrument of one module: a MeasureSet gauge with one field per reading of the module's
// first report.
type moduleMetrics struct {
	gauge  metrix.SnapshotMeasureSetGauge
	fields []int // moduleDDM indices of the gauge fields
}

// newModuleMetrics selects the gauge fields from the first readings of a module. It does not write their values: a
// module first reports during Check, which publishes nothing.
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
