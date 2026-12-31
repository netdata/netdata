// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func TestBadPoolSnapshotPreservesHTTP(t *testing.T) {
	for name, change := range map[string]func(*metricsv1.ScopeMetrics){
		"start in the future": func(s *metricsv1.ScopeMetrics) {
			p := s.Metrics[0].GetGauge().DataPoints[0]
			p.StartTimeUnixNano = p.TimeUnixNano + uint64(time.Minute)
		},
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
			row.Attributes[0].Value.Value = &commonv1.AnyValue_StringValue{StringValue: fmt.Sprintf("%08d-d701-44b5-b3fd-51bba1efa402", n)}
			g.DataPoints = append(g.DataPoints, row)
		}
	}
}

func TestLatePoolMetric(t *testing.T) {
	s := admittedStore()
	req := readFixture(t)
	pools := req.ResourceMetrics[0].ScopeMetrics[1]
	late := proto.Clone(pools.Metrics[2]).(*metricsv1.Metric)
	late.GetGauge().DataPoints[0].TimeUnixNano -= uint64(maxDelay)
	pools.Metrics = append(pools.Metrics, late)
	_, err := s.Ingest(fixtureInstance, req, observed)
	require.Error(t, err)
	assert.Equal(t, "Skipped late data", s.Snapshot(observed, maxAge)[0].Pools)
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

// poolExportOf has one pool for each pair of ID and name. An agent of an earlier build
// sends no name, which is nil here.
func poolExportOf(t *testing.T, pools map[int]any) *collectorv1.ExportMetricsServiceRequest {
	t.Helper()
	req := readFixture(t)
	r := req.ResourceMetrics[0]
	r.ScopeMetrics = r.ScopeMetrics[1:]
	scope := r.ScopeMetrics[0]
	template := proto.CloneOf(scope)
	for _, m := range scope.Metrics {
		m.GetGauge().DataPoints = nil
	}
	for n, name := range pools {
		addPool(scope, template, n)
		if name != nil {
			limits := scope.Metrics[2].GetGauge().DataPoints
			limit := limits[len(limits)-1]
			limit.Attributes = append(limit.Attributes, &commonv1.KeyValue{
				Key:   "pool.name",
				Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: name.(string)}},
			})
		}
	}
	return req
}

func TestPoolLabels(t *testing.T) {
	const (
		first  = "00000001-d701-44b5-b3fd-51bba1efa402"
		second = "00000002-d701-44b5-b3fd-51bba1efa402"
		third  = "00000003-d701-44b5-b3fd-51bba1efa402"
		suffix = "-00000002"
	)
	for name, test := range map[string]struct {
		// exports has the names of the pools by number for each second.
		exports []map[int]any
		// want is for the last second.
		want map[string]string
	}{
		"one pool": {
			exports: []map[int]any{{1: "orders"}},
			want:    map[string]string{first: "orders"},
		},
		"no name": {
			exports: []map[int]any{{1: nil, 2: " "}},
			want:    map[string]string{first: first, second: second},
		},
		"different names": {
			exports: []map[int]any{{1: "orders", 2: "stock"}},
			want:    map[string]string{first: "orders", second: "stock"},
		},
		"a second pool with the same name": {
			exports: []map[int]any{{1: "orders"}, {1: "orders", 2: "orders"}},
			want:    map[string]string{first: "orders", second: "orders" + suffix},
		},
		"the first of two pools closes": {
			exports: []map[int]any{{1: "orders"}, {1: "orders", 2: "orders"}, {2: "orders"}},
			want:    map[string]string{second: "orders" + suffix},
		},
		"a pool replaces another one": {
			exports: []map[int]any{{1: "orders"}, {2: "orders"}},
			want:    map[string]string{second: "orders"},
		},
		"a name that ends like an ID": {
			exports: []map[int]any{{1: "orders", 2: "orders-00000003"}, {1: "orders", 2: "orders-00000003", 3: "orders"}},
			want:    map[string]string{first: "orders", second: "orders-00000003", third: third},
		},
		// The Agent makes the same chart ID of all of these.
		"names that differ only in characters without a place in a chart ID": {
			exports: []map[int]any{{1: "Käufe #1"}, {1: "Käufe #1", 2: "K~ufe =1"}},
			want:    map[string]string{first: "Käufe #1", second: "K~ufe =1" + suffix},
		},
		"nothing but such characters": {
			exports: []map[int]any{{1: "订单"}, {1: "订单", 2: "库存"}},
			want:    map[string]string{first: "订单", second: "库存" + suffix},
		},
		"control characters and quotes": {
			exports: []map[int]any{{1: "\tor'der\"s\n\\"}},
			want:    map[string]string{first: "_or_der_s__"},
		},
		"long": {
			exports: []map[int]any{{1: strings.Repeat("ä", 1000)}},
			want:    map[string]string{first: strings.Repeat("ä", 128)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			var got map[string]string
			for i, pools := range test.exports {
				now := observed.Add(time.Duration(i) * time.Second)
				req := poolExportOf(t, pools)
				at(req, now)
				_, err := s.Ingest(fixtureInstance, req, now)
				require.NoError(t, err)
				rows := s.Collect(now, maxAge)
				require.Len(t, rows, 1)
				got = make(map[string]string)
				for _, pool := range rows[0].PoolSamples {
					got[pool.ID] = pool.Label
				}
			}
			assert.Equal(t, test.want, got)
		})
	}

	// Neither of two pools that appear at once can claim the name, so a restart does not
	// swap their charts.
	s := admittedStore()
	_, err := s.Ingest(fixtureInstance, poolExportOf(t, map[int]any{1: "orders", 2: "orders"}), observed)
	require.NoError(t, err)
	labels := make(map[string]bool)
	for _, pool := range s.Collect(observed, maxAge)[0].PoolSamples {
		labels[pool.Label] = true
	}
	assert.Len(t, labels, 2)
	assert.NotContains(t, labels, "orders")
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
