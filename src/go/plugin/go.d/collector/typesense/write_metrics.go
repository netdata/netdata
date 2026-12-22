// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

import (
	"math"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writeHealth turns on the state of the node: its resource error, else "ok" when it is healthy. An unknown resource
// error, or an unhealthy node without one, turns on no state.
func (m *metrics) writeHealth(health *healthResponse) {
	state := strings.ToLower(health.ResourceError)
	if state == "" && *health.OK {
		state = "ok"
	}
	if slices.Contains(healthStates, state) {
		m.health.Enable(state)
	} else {
		m.health.Enable()
	}
}

// writeStats leaves a gap for every reading when stats is nil (Typesense rejected the API key after the stats charts
// appeared), and for a reading that does not fit the integer values of a chart.
func (m *metrics) writeStats(stats *statsResponse) {
	var s statsResponse
	if stats != nil {
		s = *stats
	}
	// charts.yaml divides the request rates by 1000; latencies are already in milliseconds.
	fields := map[string]metrix.SampleValue{
		"total_requests_per_second":      s.TotalRequestsPerSecond * 1000,
		"search_requests_per_second":     s.SearchRequestsPerSecond * 1000,
		"write_requests_per_second":      s.WriteRequestsPerSecond * 1000,
		"import_requests_per_second":     s.ImportRequestsPerSecond * 1000,
		"delete_requests_per_second":     s.DeleteRequestsPerSecond * 1000,
		"overloaded_requests_per_second": s.OverloadedRequestsPerSecond * 1000,
		"search_latency_ms":              s.SearchLatencyMs,
		"write_latency_ms":               s.WriteLatencyMs,
		"import_latency_ms":              s.ImportLatencyMs,
		"delete_latency_ms":              s.DeleteLatencyMs,
	}
	for name, value := range fields {
		if stats == nil || value < math.MinInt64 || value >= math.MaxInt64 {
			fields[name] = math.NaN()
		}
	}
	m.stats.ObserveFields(fields)
}
