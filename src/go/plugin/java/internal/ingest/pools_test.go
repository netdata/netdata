// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func TestBadPoolSnapshotPreservesHTTP(t *testing.T) {
	for name, change := range map[string]func(*metricsv1.ScopeMetrics){
		"scope":          func(s *metricsv1.ScopeMetrics) { s.Scope.Name = "unknown" },
		"version":        func(s *metricsv1.ScopeMetrics) { s.Scope.Version = "unknown" },
		"unit":           func(s *metricsv1.ScopeMetrics) { s.Metrics[0].Unit = "pool" },
		"missing field":  func(s *metricsv1.ScopeMetrics) { s.Metrics = s.Metrics[:2] },
		"duplicate pool": func(s *metricsv1.ScopeMetrics) { s.Metrics = append(s.Metrics, s.Metrics[0]) },
		"unexpected state": func(s *metricsv1.ScopeMetrics) {
			s.Metrics[0].GetGauge().DataPoints[0].Attributes[1].Value.Value = &commonv1.AnyValue_StringValue{StringValue: "pending"}
		},
		"wrong id": func(s *metricsv1.ScopeMetrics) {
			s.Metrics[1].GetGauge().DataPoints[0].Attributes[0].Value.Value = &commonv1.AnyValue_StringValue{StringValue: "raw-name"}
		},
		"wrong time": func(s *metricsv1.ScopeMetrics) { s.Metrics[2].GetGauge().DataPoints[0].TimeUnixNano-- },
		"numeric type": func(s *metricsv1.ScopeMetrics) {
			s.Metrics[2].GetGauge().DataPoints[0].Value = &metricsv1.NumberDataPoint_AsDouble{AsDouble: 1.5}
		},
		"negative": func(s *metricsv1.ScopeMetrics) {
			s.Metrics[1].GetGauge().DataPoints[0].Value = &metricsv1.NumberDataPoint_AsInt{AsInt: -1}
		},
		"no maximum": func(s *metricsv1.ScopeMetrics) {
			s.Metrics[2].GetGauge().DataPoints[0].Value = &metricsv1.NumberDataPoint_AsInt{AsInt: 0}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			req := readFixture(t)
			_, err := s.Ingest(fixtureInstance, req, observed)
			require.NoError(t, err)
			require.Len(t, s.Collect(observed, maxAge), 1)
			now := observed.Add(time.Second)
			at(req, now)
			change(req.ResourceMetrics[0].ScopeMetrics[1])
			result, err := s.Ingest(fixtureInstance, req, now)
			require.Error(t, err)
			assert.Equal(t, 3, result.Accepted)
			rows := s.Collect(now, maxAge)
			require.Len(t, rows, 1)
			assert.NotNil(t, rows[0].Interval)
			assert.Empty(t, rows[0].PoolSamples)
			assert.Contains(t, s.Snapshot(now, maxAge)[0].Pools, "invalid")
		})
	}
}

func addPool(scope, template *metricsv1.ScopeMetrics, n int) {
	for i, m := range template.Metrics {
		g := scope.Metrics[i].GetGauge()
		for _, p := range m.GetGauge().DataPoints {
			row := proto.CloneOf(p)
			row.Attributes[0].Value.Value = &commonv1.AnyValue_StringValue{StringValue: fmt.Sprintf("8e241975-d701-44b5-b3fd-%012d", n)}
			g.DataPoints = append(g.DataPoints, row)
		}
	}
}

func TestPoolRegistrationBudgetAndReplacement(t *testing.T) {
	req := readFixture(t)
	r := req.ResourceMetrics[0]
	r.ScopeMetrics = r.ScopeMetrics[1:]
	scope := r.ScopeMetrics[0]
	template := proto.CloneOf(scope)
	for _, m := range scope.Metrics {
		m.GetGauge().DataPoints = nil
	}
	for i := range 16 {
		addPool(scope, template, i)
	}
	// A loader that reaches its limit keeps publishing healthy pools.
	g := scope.Metrics[2].GetGauge()
	marker := proto.CloneOf(g.DataPoints[0])
	marker.Attributes[0].Value.Value = &commonv1.AnyValue_StringValue{StringValue: "overflow"}
	marker.Value = &metricsv1.NumberDataPoint_AsInt{AsInt: 1}
	g.DataPoints = append(g.DataPoints, marker)
	s := admittedStore()
	_, err := s.Ingest(fixtureInstance, req, observed)
	require.NoError(t, err)
	assert.Contains(t, s.Snapshot(observed, maxAge)[0].Pools, "more are not monitored")
	assert.Len(t, s.Collect(observed, maxAge)[0].PoolSamples, 16)
	// A second loader cannot expand the per-JVM budget.
	addPool(scope, template, 16)
	now := observed.Add(time.Second)
	at(req, now)
	_, err = s.Ingest(fixtureInstance, req, now)
	require.Error(t, err)
	assert.Empty(t, s.Collect(now, maxAge))
	r.ScopeMetrics[0] = template
	now = now.Add(time.Second)
	at(req, now)
	_, err = s.Ingest(fixtureInstance, req, now)
	require.NoError(t, err)
	pools := s.Collect(now, maxAge)[0].PoolSamples
	require.Len(t, pools, 1)
	assert.Equal(t, "8e241975-d701-44b5-b3fd-51bba1efa402", pools[0].ID)
}

func TestAllStatusCodesFitOneJobExport(t *testing.T) {
	req := readFixture(t)
	r := req.ResourceMetrics[0]
	h := r.ScopeMetrics[0].Metrics[0].GetHistogram()
	base := h.DataPoints[0]
	base.Min, base.Max = proto.Float64(.003), proto.Float64(.003)
	h.DataPoints = nil
	for status := 100; status < 600; status++ {
		p := proto.CloneOf(base)
		p.Attributes[0].Value.Value = &commonv1.AnyValue_IntValue{IntValue: int64(status)}
		h.DataPoints = append(h.DataPoints, p)
	}
	base.Attributes = nil
	h.DataPoints = append(h.DataPoints, base)
	extra := proto.CloneOf(r.ScopeMetrics[0])
	extra.Scope.Name = "io.opentelemetry.servlet-5.0"
	r.ScopeMetrics = append(r.ScopeMetrics, extra)
	pools := r.ScopeMetrics[1]
	one := proto.CloneOf(pools)
	for i := range 15 {
		addPool(pools, one, i)
	}
	t.Logf("Serialized fixture with 1002 status histograms and 16 pools uses %d bytes", proto.Size(req))
	require.Less(t, proto.Size(req), 384<<10)
	s := admittedStore()
	result, err := s.Ingest(fixtureInstance, req, observed)
	require.NoError(t, err)
	assert.Equal(t, Result{Accepted: 1067}, result)
	assert.Contains(t, s.Snapshot(observed, maxAge)[0].HTTP, "7014 requests, 1400 server errors, 14 without a status code, since")
}
