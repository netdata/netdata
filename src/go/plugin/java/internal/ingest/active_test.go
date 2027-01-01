// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// withActive adds the requests in progress to the scope of the HTTP metrics.
func withActive(req *collectorv1.ExportMetricsServiceRequest, requests int64) *metricsv1.Metric {
	metric := &metricsv1.Metric{
		Name: metricActive,
		Unit: "{requests}",
		Data: &metricsv1.Metric_Sum{
			Sum: &metricsv1.Sum{
				AggregationTemporality: metricsv1.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
				DataPoints: []*metricsv1.NumberDataPoint{{
					StartTimeUnixNano: uint64(observed.Add(-time.Minute).UnixNano()),
					TimeUnixNano:      uint64(observed.UnixNano()),
					Value:             &metricsv1.NumberDataPoint_AsInt{AsInt: requests},
				}},
			},
		},
	}
	scope := req.ResourceMetrics[0].ScopeMetrics[0]
	scope.Metrics = append(scope.Metrics, metric)
	return metric
}

func TestActiveRequests(t *testing.T) {
	number := func(n int64) *int64 { return &n }
	type export struct {
		req    *collectorv1.ExportMetricsServiceRequest
		metric *metricsv1.Metric
		point  *metricsv1.NumberDataPoint
	}
	for name, test := range map[string]struct {
		change func(export)
		want   *int64
	}{
		"in progress": {change: func(export) {}, want: number(5)},
		"none":        {change: func(e export) { e.point.Value = &metricsv1.NumberDataPoint_AsInt{} }, want: number(0)},
		"before the first response": {
			change: func(e export) {
				scope := e.req.ResourceMetrics[0].ScopeMetrics[0]
				scope.Metrics = scope.Metrics[1:]
			},
			want: number(5),
		},
		"two instrumentations": {
			change: func(e export) {
				withActive(e.req, 2)
				r := e.req.ResourceMetrics[0]
				first := r.ScopeMetrics[0]
				r.ScopeMetrics = append(r.ScopeMetrics, &metricsv1.ScopeMetrics{
					SchemaUrl: first.SchemaUrl,
					Scope: &commonv1.InstrumentationScope{
						Name:    servletScope,
						Version: first.Scope.Version,
					},
					Metrics: first.Metrics[2:],
				})
				first.Metrics = first.Metrics[:2]
			},
			want: number(7),
		},
		"twice":               {change: func(e export) { withActive(e.req, 2) }},
		"below zero":          {change: func(e export) { e.point.Value = &metricsv1.NumberDataPoint_AsInt{AsInt: -1} }},
		"another type":        {change: func(e export) { e.point.Value = &metricsv1.NumberDataPoint_AsDouble{AsDouble: 5} }},
		"another unit":        {change: func(e export) { e.metric.Unit = "s" }},
		"a counter":           {change: func(e export) { e.metric.GetSum().IsMonotonic = true }},
		"with attributes":     {change: func(e export) { e.point.Attributes = []*commonv1.KeyValue{{Key: "http.route"}} }},
		"late":                {change: func(e export) { e.point.TimeUnixNano -= uint64(maxDelay) }},
		"another version":     {change: func(e export) { e.req.ResourceMetrics[0].ScopeMetrics[0].Scope.Version = "1" }},
		"another HTTP server": {change: func(e export) { e.req.ResourceMetrics[0].ScopeMetrics[0].Scope.Name = "other" }},
		"a gauge":             {change: func(e export) { e.metric.Data = &metricsv1.Metric_Gauge{} }},
		"changes only": {change: func(e export) {
			e.metric.GetSum().AggregationTemporality = metricsv1.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			req := httpOnly(t)
			metric := withActive(req, 5)
			test.change(export{req: req, metric: metric, point: metric.GetSum().DataPoints[0]})
			_, err := s.Ingest(fixtureInstance, req, observed)
			assert.Equal(t, test.want == nil, err != nil)
			var got *int64
			for _, app := range s.Collect(observed, maxAge) {
				got = app.ActiveRequests
			}
			assert.Equal(t, test.want, got)
			assert.Empty(t, s.Collect(observed.Add(time.Second), maxAge), "nobody knows how many there are now")
		})
	}
}

// Requests that hang complete nothing, and the application stays visible.
func TestActiveRequestsWithoutResponses(t *testing.T) {
	req := httpOnly(t)
	s := collectingStore(t, req)
	withActive(req, 80)
	for i := range 3 {
		now := observed.Add(time.Duration(i+1) * time.Second)
		at(req, now)
		_, err := s.Ingest(fixtureInstance, req, now)
		require.NoError(t, err)
		app := s.Collect(now, maxAge)[0]
		assert.EqualValues(t, 80, *app.ActiveRequests)
		assert.Zero(t, app.Interval.Requests)
		assert.Contains(t, s.Snapshot(now, maxAge)[0].HTTP, "Collecting")
	}
	_, err := s.Ingest(fixtureInstance, req, observed.Add(3*time.Second))
	require.Error(t, err, "the same export again")
	assert.Empty(t, s.Collect(observed.Add(3*time.Second), maxAge))
}
