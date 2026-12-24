// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

var observed = time.Unix(1791540100, 0)

const maxAge = 5 * time.Second

func readFixture(t testing.TB, version string) *collectorv1.ExportMetricsServiceRequest {
	t.Helper()
	data, err := os.ReadFile("testdata/java-" + version + ".json")
	require.NoError(t, err)
	req := new(collectorv1.ExportMetricsServiceRequest)
	require.NoError(t, protojson.Unmarshal(data, req))
	return req
}

func admittedStore() *Store {
	s := New()
	s.Admit("fixture-instance", "fixture-service")
	return s
}

func at(req *collectorv1.ExportMetricsServiceRequest, now time.Time) {
	for _, scope := range req.ResourceMetrics[0].ScopeMetrics {
		for _, m := range scope.Metrics {
			for _, p := range m.GetHistogram().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
			}
			for _, p := range m.GetGauge().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
			}
		}
	}
}

func httpOnly(t testing.TB) *collectorv1.ExportMetricsServiceRequest {
	t.Helper()
	req := readFixture(t, "2.34.0")
	r := req.ResourceMetrics[0]
	r.ScopeMetrics = r.ScopeMetrics[:1]
	return req
}

func TestAdmission(t *testing.T) {
	for name, change := range map[string]func(*collectorv1.ExportMetricsServiceRequest){
		"empty": func(req *collectorv1.ExportMetricsServiceRequest) { req.ResourceMetrics = nil },
		"duplicate": func(req *collectorv1.ExportMetricsServiceRequest) {
			req.ResourceMetrics = append(req.ResourceMetrics, req.ResourceMetrics[0])
		},
		"duplicate identity": func(req *collectorv1.ExportMetricsServiceRequest) {
			r := req.ResourceMetrics[0].Resource
			r.Attributes = append(r.Attributes, r.Attributes[0])
		},
		"wrong application": func(req *collectorv1.ExportMetricsServiceRequest) {
			req.ResourceMetrics[0].Resource.Attributes[1].Value.Value = &commonv1.AnyValue_StringValue{StringValue: "other"}
		},
		"unadmitted": func(req *collectorv1.ExportMetricsServiceRequest) {
			req.ResourceMetrics[0].Resource.Attributes[0].Value.Value = &commonv1.AnyValue_StringValue{StringValue: "other"}
		},
		"schema drift": func(req *collectorv1.ExportMetricsServiceRequest) { req.ResourceMetrics[0].SchemaUrl = "other" },
		"legacy exporter": func(req *collectorv1.ExportMetricsServiceRequest) {
			req.ResourceMetrics = readFixture(t, "2.32.0").ResourceMetrics
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			req := readFixture(t, "2.34.0")
			change(req)
			_, err := s.Ingest(req, observed)
			require.Error(t, err)
			require.Empty(t, s.Collect(observed, maxAge))
		})
	}
}

func TestIndependentStatusAndPublication(t *testing.T) {
	s := admittedStore()
	req := readFixture(t, "2.34.0")
	result, err := s.Ingest(req, observed)
	require.NoError(t, err)
	assert.Equal(t, Result{Accepted: 6}, result)
	snapshot := s.Snapshot(observed, maxAge)
	require.Len(t, snapshot, 1)
	assert.Equal(t, Application{
		Application: "fixture-service", Instance: "fixture-instance", LastSeen: observed,
		HTTP:  "Baseline only · 20 requests, 7 5xx, 0 unclassified since " + observed.Add(-time.Second).UTC().Format(time.RFC3339),
		Pools: "1 observed", Fresh: true,
	}, snapshot[0])
	rows := s.Collect(observed, maxAge)
	require.Len(t, rows, 1)
	assert.Nil(t, rows[0].Interval)
	assert.Equal(t, []Pool{{ID: "8e241975-d701-44b5-b3fd-51bba1efa402", Active: 3, Idle: 7, Waiting: 0, Limit: 10}}, rows[0].PoolSamples)
	require.Empty(t, s.Collect(observed, maxAge))
	assert.Equal(t, snapshot, s.Snapshot(observed, maxAge))
	result, err = s.Ingest(req, observed.Add(time.Second))
	require.Error(t, err)
	assert.Equal(t, Result{Rejected: 6}, result)
	require.Empty(t, s.Collect(observed.Add(time.Second), maxAge))
	stale := s.Snapshot(observed.Add(maxAge), maxAge)[0]
	assert.False(t, stale.Fresh)
	assert.Contains(t, stale.HTTP, "Stale")
	assert.Contains(t, stale.Pools, "Stale")
	assert.Equal(t, observed, stale.LastSeen)
	s.Remove("fixture-instance")
	assert.Empty(t, s.Snapshot(observed, maxAge))
	s.Admit("fixture-instance", "fixture-service")
	_, err = s.Ingest(req, observed)
	require.NoError(t, err)
	assert.Nil(t, s.Collect(observed, maxAge)[0].Interval)
}

func BenchmarkIngestCollect(b *testing.B) {
	s := admittedStore()
	req := readFixture(b, "2.34.0")
	now := observed
	_, err := s.Ingest(req, now)
	require.NoError(b, err)
	s.Collect(now, maxAge)
	b.ReportAllocs()
	for b.Loop() {
		now = now.Add(time.Second)
		at(req, now)
		if _, err := s.Ingest(req, now); err != nil {
			b.Fatal(err)
		}
		if len(s.Collect(now, maxAge)) != 1 {
			b.Fatal("missing export")
		}
	}
}
