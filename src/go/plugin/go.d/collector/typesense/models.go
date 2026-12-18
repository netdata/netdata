// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

// healthResponse is the answer of GET /health.
// https://typesense.org/docs/30.1/api/cluster-operations.html#health
type healthResponse struct {
	OK            *bool  `json:"ok"`
	ResourceError string `json:"resource_error"`
}

// statsResponse holds the charted fields of GET /stats.json.
// https://typesense.org/docs/30.1/api/cluster-operations.html#api-stats
type statsResponse struct {
	TotalRequestsPerSecond      float64 `json:"total_requests_per_second"`
	SearchRequestsPerSecond     float64 `json:"search_requests_per_second"`
	WriteRequestsPerSecond      float64 `json:"write_requests_per_second"`
	ImportRequestsPerSecond     float64 `json:"import_requests_per_second"`
	DeleteRequestsPerSecond     float64 `json:"delete_requests_per_second"`
	OverloadedRequestsPerSecond float64 `json:"overloaded_requests_per_second"`
	SearchLatencyMs             float64 `json:"search_latency_ms"`
	WriteLatencyMs              float64 `json:"write_latency_ms"`
	ImportLatencyMs             float64 `json:"import_latency_ms"`
	DeleteLatencyMs             float64 `json:"delete_latency_ms"`
}
