// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/prometheus"
)

func (c *Collector) writeMetrics(families prometheus.MetricFamilies) {
	// ObservePoint copies its input. Reuse one buffer in the field order declared
	// in newCollectorMetrics, including gaps for previously discovered operations.
	var values [4]float64
	for count, op := range c.metrics.operations {
		values[0], _ = sample(families[count])
		values[1], _ = sample(families[op.sum])
		fields := values[:2]
		if op.received != "" {
			values[2], _ = sample(families[op.received])
			values[3], _ = sample(families[op.sent])
			fields = values[:]
		}
		op.gauge.ObservePoint(metrix.MeasureSetPoint{
			Values: fields,
		})
	}
	if c.srvType == srvTypeSQL {
		c.metrics.writeConnections(families)
	}
}

func (m *collectorMetrics) writeConnections(families prometheus.MetricFamilies) {
	used, _ := sample(families[metricSqlConnTotal])
	active, _ := sample(families[metricSqlActiveConnTotal])
	established, _ := sample(families[metricSqlNewConnTotal])
	overLimit, _ := sample(families[metricSqlConnOverLimitTotal])
	available := math.NaN()
	if limit, ok := sample(families.GetGauge(metricSqlMaxConnTotal)); ok && limit > 0 {
		// The original calculation subtracts only a reported gauge from the limit.
		available = limit
		if inUse, ok := sample(families.GetGauge(metricSqlConnTotal)); ok {
			available -= inUse
		}
	}
	m.connections.ObserveFields(map[string]float64{
		"available":   available,
		"used":        used,
		"active":      active,
		"established": established,
		"over_limit":  overLimit,
	})
}
