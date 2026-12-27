// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"time"

	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// Netdata's extension exports this constant, so that an application without
// traffic and pools still shows that the agent works.
const (
	metricPresence = "netdata.agent.loaded"
	presenceScope  = "org.netdata.agent"
)

func presenceTime(scope *metricsv1.ScopeMetrics, m *metricsv1.Metric, now time.Time) (uint64, bool) {
	points := m.GetGauge().GetDataPoints()
	if scope.GetScope().GetName() != presenceScope || len(points) != 1 || points[0].GetAsInt() != 1 ||
		!current(points[0].GetTimeUnixNano(), now, exportWindow) {
		return 0, false
	}
	return points[0].GetTimeUnixNano(), true
}
