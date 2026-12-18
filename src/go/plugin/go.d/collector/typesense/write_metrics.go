// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

import (
	"math"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) writeHealth(health healthResponse) {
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

func (m *metrics) writeStats(stats statsResponse, available bool) {
	// Request rates are emitted in thousandths. Latencies are already in milliseconds.
	fields := map[string]metrix.SampleValue{
		"total_requests_per_second":      stats.TotalRequestsPerSecond * 1000,
		"search_requests_per_second":     stats.SearchRequestsPerSecond * 1000,
		"write_requests_per_second":      stats.WriteRequestsPerSecond * 1000,
		"import_requests_per_second":     stats.ImportRequestsPerSecond * 1000,
		"delete_requests_per_second":     stats.DeleteRequestsPerSecond * 1000,
		"overloaded_requests_per_second": stats.OverloadedRequestsPerSecond * 1000,
		"search_latency_ms":              stats.SearchLatencyMs,
		"write_latency_ms":               stats.WriteLatencyMs,
		"import_latency_ms":              stats.ImportLatencyMs,
		"delete_latency_ms":              stats.DeleteLatencyMs,
	}
	// Preserve gaps after a 401 and for readings that cannot fit the integer wire format.
	for name, value := range fields {
		if !available || value < -1<<63 || value >= 1<<63 {
			fields[name] = math.NaN()
		}
	}
	m.stats.ObserveFields(fields)
}
