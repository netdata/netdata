// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/prometheus"
)

// writeOperations publishes the totals of the operations and returns the RPC services they belong to.
func (m *collectorMetrics) writeOperations(families prometheus.MetricFamilies) map[string]bool {
	services := make(map[string]bool)
	for name, family := range families {
		value, ok := serverValue(family)
		if !ok {
			continue
		}
		metric, ok := parseOperationMetric(name)
		if !ok {
			continue
		}
		switch metric.component {
		case "consensus", "tserver":
			services[metric.service] = true
			m.rpc.observe(metric.reading, value, metric.service, metric.operation)
		case "master":
			switch metric.service {
			case "MasterClient":
				m.masterClient.observe(metric.reading, value, metric.operation)
			case "MasterDdl":
				m.masterDDL.observe(metric.reading, value, metric.operation)
			}
		case "cqlserver":
			if isStatement(metric.operation) {
				m.ycql.observe(metric.reading, value, metric.operation)
			}
		case "ysqlserver":
			if isStatement(metric.operation) {
				m.ysql.observe(metric.reading, value, metric.operation)
			}
		}
	}
	return services
}

func (c operationCounters) observe(reading operationReading, total float64, labels ...string) {
	if vec, ok := c[reading]; ok {
		vec.WithLabelValues(labels...).ObserveTotal(total)
	}
}

// isStatement tells statement types, such as SelectStmt and OtherStmts, from the other things a SQL processor measures.
func isStatement(operation string) bool {
	return strings.HasSuffix(operation, "Stmt") || strings.HasSuffix(operation, "Stmts")
}

func (m *connectionMetrics) write(families prometheus.MetricFamilies) {
	used, ok := serverValue(families[metricYSQLConnections])
	if ok {
		m.used.Observe(used)
	}
	if limit, ok := serverValue(families[metricYSQLMaxConnections]); ok && limit > 0 {
		m.available.Observe(limit - used)
	}
	if active, ok := serverValue(families[metricYSQLActiveConnections]); ok {
		m.active.Observe(active)
	}
	if established, ok := serverValue(families[metricYSQLNewConnections]); ok {
		m.established.ObserveTotal(established)
	}
	if rejected, ok := serverValue(families[metricYSQLOverLimitConnections]); ok {
		m.overLimit.ObserveTotal(rejected)
	}
}
