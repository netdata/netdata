// SPDX-License-Identifier: GPL-3.0-or-later

package samba

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// Each profile key identifies one field of a labeled measure set. The layout is fixed at discovery,
// so every poll can fill a fresh slice in any input order.
type profileMetrics struct {
	fields map[string]int
	calls  []callMetric
}

type callMetric struct {
	gauge      metrix.SnapshotMeasureSetGauge
	start, end int
}

func (m *profileMetrics) write(values []float64) {
	for _, call := range m.calls {
		call.gauge.ObservePoint(metrix.MeasureSetPoint{Values: values[call.start:call.end]})
	}
}
