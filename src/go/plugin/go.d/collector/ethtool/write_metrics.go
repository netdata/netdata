// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ethtool

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// readingScale is the factor of the integer thousandths written for each reading; every dimension in charts.yaml
// divides by it.
const readingScale = 1000

// write observes the readings of one poll. A field missing from the poll, or not finite, is a gap: its chart stays
// and shows no value.
func (m *moduleMetrics) write(ddm moduleDDM) {
	values := make([]float64, len(m.fields))
	for i, field := range m.fields {
		values[i] = math.NaN()
		if v := ddm[field]; v != nil {
			scaled := *v * readingScale
			if !math.IsInf(scaled, 0) {
				values[i] = math.Trunc(scaled)
			}
		}
	}
	m.gauge.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	})
}
