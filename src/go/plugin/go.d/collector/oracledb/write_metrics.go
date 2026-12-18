// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"maps"
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) write(s *snapshot) {
	m.sysMetrics.ObserveFields(withGaps(s.sysMetrics, sysMetricFields))
	m.sysStat.ObserveFields(withGaps(s.sysStat, sysStatFields))
	m.writeWaitClasses(s.waitClasses)
	m.writeTablespaces(s.tablespaces)
}

func (m *metrics) writeWaitClasses(classes map[string]float64) {
	for class, wait := range classes {
		m.waitClass.WithLabelValues(class).ObservePoint(metrix.MeasureSetPoint{
			Values: []float64{wait},
		})
	}
}

func (m *metrics) writeTablespaces(spaces map[string]tablespace) {
	// A Vec would retain every tablespace name seen over the job's lifetime.
	// Reuse compiled labels only for the current set of tablespaces.
	maps.DeleteFunc(m.spaceLabels, func(name string, _ tablespaceLabels) bool {
		_, ok := spaces[name]
		return !ok
	})
	for name, space := range spaces {
		labels, ok := m.spaceLabels[name]
		if !ok || labels.autoextend != space.autoextend {
			labels = tablespaceLabels{
				autoextend: space.autoextend,
				set: m.meter.LabelSet(
					metrix.Label{
						Key:   "tablespace",
						Value: name,
					},
					metrix.Label{
						Key:   "autoextend_status",
						Value: space.autoextend,
					},
				),
			}
			m.spaceLabels[name] = labels
		}
		m.tablespace.ObservePoint(metrix.MeasureSetPoint{
			Values: []float64{space.utilization, space.available, space.used},
		}, labels.set)
	}
}

// withGaps adds the fields that the query did not return as unavailable, so their dimensions show a gap.
func withGaps(values map[string]float64, fields map[string]string) map[string]float64 {
	for _, name := range fields {
		if _, ok := values[name]; !ok {
			values[name] = math.NaN()
		}
	}
	return values
}
