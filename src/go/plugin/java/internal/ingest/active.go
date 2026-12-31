// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"math"
	"time"

	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// metricActive is absent in JVMs with an earlier bundle, which keep running after an update.
const metricActive = "netdata.http.active"

// activeExport has the requests in progress of one export.
type activeExport struct {
	requests int64
	// stamp is the time of the newest point.
	stamp   uint64
	scopes  map[string]bool
	rows    int
	invalid bool
}

type activeState struct {
	stamp uint64
}

func (e *activeExport) add(scope *metricsv1.ScopeMetrics, m *metricsv1.Metric, now time.Time) {
	e.rows += max(1, pointCount(m))
	if e.invalid || !e.record(scope, m, now) {
		e.invalid = true
	}
}

// record adds the requests of one instrumentation. A request counts in only one of them.
func (e *activeExport) record(scope *metricsv1.ScopeMetrics, m *metricsv1.Metric, now time.Time) bool {
	source, sum := scope.GetScope(), m.GetSum()
	if !validHTTPSource(scope) || e.scopes[source.GetName()] || m.GetUnit() != "{requests}" ||
		sum.GetAggregationTemporality() != metricsv1.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE ||
		sum.GetIsMonotonic() || len(sum.GetDataPoints()) != 1 {
		return false
	}
	p := sum.DataPoints[0]
	value, ok := p.Value.(*metricsv1.NumberDataPoint_AsInt)
	if !ok || value.AsInt < 0 || value.AsInt > math.MaxInt32 || len(p.Attributes) != 0 || p.Flags != 0 ||
		!current(p.TimeUnixNano, now, maxDelay) {
		return false
	}
	if e.scopes == nil {
		e.scopes = make(map[string]bool)
	}
	e.scopes[source.GetName()] = true
	e.requests += value.AsInt
	e.stamp = max(e.stamp, p.TimeUnixNano)
	return true
}

func (s *activeState) update(e activeExport, result *Result) *int64 {
	if e.rows == 0 {
		return nil
	}
	if e.invalid || e.stamp <= s.stamp {
		result.Rejected += e.rows
		return nil
	}
	result.Accepted += e.rows
	s.stamp = e.stamp
	return &e.requests
}
