// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

var observed = time.Unix(1791540100, 0)

const (
	maxAge             = 5 * time.Second
	fixtureInstance    = "8388608:12345"
	fixtureApplication = "checkout.jar"
)

func readFixture(t testing.TB) *collectorv1.ExportMetricsServiceRequest {
	t.Helper()
	data, err := os.ReadFile("testdata/java-2.34.0.json")
	require.NoError(t, err)
	req := new(collectorv1.ExportMetricsServiceRequest)
	require.NoError(t, protojson.Unmarshal(data, req))
	return req
}

func admittedStore() *Store {
	s := New()
	s.Admit(fixtureInstance, fixtureApplication)
	return s
}

// collectingStore has taken a first export and announced its charts.
func collectingStore(t *testing.T, first *collectorv1.ExportMetricsServiceRequest) *Store {
	t.Helper()
	s := admittedStore()
	_, err := s.Ingest(fixtureInstance, first, observed)
	require.NoError(t, err)
	rows := s.Collect(observed, maxAge)
	require.Len(t, rows, 1)
	require.True(t, rows[0].HTTPBoundary)
	return s
}

func at(req *collectorv1.ExportMetricsServiceRequest, now time.Time) {
	for _, scope := range req.ResourceMetrics[0].ScopeMetrics {
		for _, m := range scope.Metrics {
			for _, p := range m.GetHistogram().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
			}
			for _, p := range slices.Concat(m.GetGauge().GetDataPoints(), m.GetSum().GetDataPoints()) {
				p.TimeUnixNano = uint64(now.UnixNano())
			}
		}
	}
}

func httpOnly(t testing.TB) *collectorv1.ExportMetricsServiceRequest {
	t.Helper()
	req := readFixture(t)
	r := req.ResourceMetrics[0]
	r.ScopeMetrics = r.ScopeMetrics[:1]
	return req
}

func TestRefusedEnvelope(t *testing.T) {
	for name, change := range map[string]func(*collectorv1.ExportMetricsServiceRequest){
		"empty": func(req *collectorv1.ExportMetricsServiceRequest) { req.ResourceMetrics = nil },
		"duplicate": func(req *collectorv1.ExportMetricsServiceRequest) {
			req.ResourceMetrics = append(req.ResourceMetrics, req.ResourceMetrics[0])
		},
		"resource attributes": func(req *collectorv1.ExportMetricsServiceRequest) {
			req.ResourceMetrics[0].Resource.Attributes = []*commonv1.KeyValue{{Key: "service.name"}}
		},
		"dropped attributes": func(req *collectorv1.ExportMetricsServiceRequest) {
			req.ResourceMetrics[0].Resource.DroppedAttributesCount = 1
		},
		"schema drift": func(req *collectorv1.ExportMetricsServiceRequest) { req.ResourceMetrics[0].SchemaUrl = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			req := readFixture(t)
			change(req)
			_, err := s.Ingest(fixtureInstance, req, observed)
			require.Error(t, err)
			require.Empty(t, s.Collect(observed, maxAge))
		})
	}
	s := admittedStore()
	_, err := s.Ingest("8388609:12345", readFixture(t), observed)
	require.Error(t, err, "not admitted")
	require.Empty(t, s.Collect(observed, maxAge))
}

func TestPresence(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*metricsv1.ScopeMetrics)
		valid  bool
	}{
		"extension":     {change: func(*metricsv1.ScopeMetrics) {}, valid: true},
		"another scope": {change: func(s *metricsv1.ScopeMetrics) { s.Scope.Name = "other" }},
		"another value": {change: func(s *metricsv1.ScopeMetrics) {
			s.Metrics[0].GetGauge().DataPoints[0].Value = &metricsv1.NumberDataPoint_AsInt{AsInt: 2}
		}},
		"no value": {change: func(s *metricsv1.ScopeMetrics) { s.Metrics[0].GetGauge().DataPoints = nil }},
		"stale": {change: func(s *metricsv1.ScopeMetrics) {
			s.Metrics[0].GetGauge().DataPoints[0].TimeUnixNano -= uint64(maxDelay)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			req := readFixture(t)
			r := req.ResourceMetrics[0]
			// An application without traffic and pools exports nothing else.
			r.ScopeMetrics = r.ScopeMetrics[2:]
			test.change(r.ScopeMetrics[0])
			result, err := s.Ingest(fixtureInstance, req, observed)
			app := s.Snapshot(observed, maxAge)[0]
			assert.Empty(t, s.Collect(observed, maxAge))
			assert.Equal(t, test.valid, app.Fresh)
			if !test.valid {
				require.Error(t, err)
				assert.Equal(t, Result{Rejected: 1}, result)
				assert.Zero(t, app.LastSeen)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, Result{Accepted: 1}, result)
			assert.Equal(t, observed, app.LastSeen)
			assert.False(t, s.Snapshot(observed.Add(maxAge), maxAge)[0].Fresh)
		})
	}
}

func TestIndependentStatusAndPublication(t *testing.T) {
	s := admittedStore()
	req := readFixture(t)
	result, err := s.Ingest(fixtureInstance, req, observed)
	require.NoError(t, err)
	assert.Equal(t, Result{Accepted: 7}, result)
	snapshot := s.Snapshot(observed, maxAge)
	require.Len(t, snapshot, 1)
	assert.Equal(t, Application{
		Name: fixtureApplication, Instance: fixtureInstance, LastSeen: observed,
		HTTP:  "Starting · 20 requests, 7 server errors since 2026-10-09 10:01 UTC",
		Pools: "Collecting · pools: 1", Fresh: true,
	}, snapshot[0])
	rows := s.Collect(observed, maxAge)
	require.Len(t, rows, 1)
	assert.Nil(t, rows[0].Interval)
	assert.Equal(t, []Pool{{
		ID:     "8e241975-d701-44b5-b3fd-51bba1efa402",
		Label:  "8e241975-d701-44b5-b3fd-51bba1efa402",
		Active: 3,
		Idle:   7,
		Limit:  10,
	}}, rows[0].PoolSamples, "an agent of an earlier build reports no name")
	require.Empty(t, s.Collect(observed, maxAge))
	assert.Equal(t, snapshot, s.Snapshot(observed, maxAge))
	result, err = s.Ingest(fixtureInstance, req, observed.Add(time.Second))
	require.Error(t, err)
	assert.Equal(t, Result{Accepted: 1, Rejected: 6}, result)
	require.Empty(t, s.Collect(observed.Add(time.Second), maxAge))
	stale := s.Snapshot(observed.Add(maxAge), maxAge)[0]
	assert.False(t, stale.Fresh)
	assert.Contains(t, stale.HTTP, "No current data")
	assert.Contains(t, stale.Pools, "No current data")
	assert.Equal(t, observed, stale.LastSeen)
	s.Remove(fixtureInstance)
	assert.Empty(t, s.Snapshot(observed, maxAge))
	s.Admit(fixtureInstance, fixtureApplication)
	_, err = s.Ingest(fixtureInstance, req, observed)
	require.NoError(t, err)
	assert.Nil(t, s.Collect(observed, maxAge)[0].Interval)
}

// The caller cannot publish the exports of a JVM before it knows its charts.
func TestCollectLeavesExceptedExports(t *testing.T) {
	s := admittedStore()
	_, err := s.Ingest(fixtureInstance, readFixture(t), observed)
	require.NoError(t, err)
	require.Empty(t, s.Collect(observed, maxAge, fixtureInstance))
	rows := s.Collect(observed, maxAge)
	require.Len(t, rows, 1)
	assert.True(t, rows[0].HTTPBoundary)
	assert.Len(t, rows[0].PoolSamples, 1)
}

func BenchmarkIngestCollect(b *testing.B) {
	s := admittedStore()
	req := readFixture(b)
	now := observed
	_, err := s.Ingest(fixtureInstance, req, now)
	require.NoError(b, err)
	s.Collect(now, maxAge)
	b.ReportAllocs()
	for b.Loop() {
		now = now.Add(time.Second)
		at(req, now)
		if _, err := s.Ingest(fixtureInstance, req, now); err != nil {
			b.Fatal(err)
		}
		if len(s.Collect(now, maxAge)) != 1 {
			b.Fatal("missing export")
		}
	}
}
