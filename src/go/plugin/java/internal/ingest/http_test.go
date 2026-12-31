// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"math"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func TestHTTPIntervalOwnership(t *testing.T) {
	req := httpOnly(t)
	scopes := req.ResourceMetrics[0]
	hist := scopes.ScopeMetrics[0].Metrics[0].GetHistogram()
	for _, p := range hist.DataPoints {
		p.Count = 0
		*p.Sum = 0
		clear(p.BucketCounts)
	}
	s := collectingStore(t, req)
	p := hist.DataPoints[0]
	p.Count, p.BucketCounts[2], *p.Sum = 1, 1, .02
	now := observed.Add(time.Second)
	at(req, now)
	_, err := s.Ingest(fixtureInstance, req, now)
	require.NoError(t, err)
	// A jittering second export reaches the same tick.
	now = now.Add(900 * time.Millisecond)
	at(req, now)
	_, err = s.Ingest(fixtureInstance, req, now)
	require.NoError(t, err)
	rows := s.Collect(now, maxAge)
	require.Len(t, rows, 1)
	got := rows[0].Interval
	require.NotNil(t, got)
	assert.Equal(t, httpTotals{Requests: 1, ServerErrors: 1}, got.httpTotals)
	require.NotNil(t, got.Duration)
	assert.Equal(t, 1.0, got.Duration.Count)
	assert.Equal(t, .02, got.Duration.Sum)
	assert.Equal(t, 0.0, got.Duration.Buckets[1].CumulativeCount)
	assert.Equal(t, 1.0, got.Duration.Buckets[2].CumulativeCount)
	now = now.Add(time.Second)
	idle := s.Collect(now, maxAge)
	require.Len(t, idle, 1)
	assert.Equal(t, httpTotals{}, idle[0].Interval.httpTotals)
	assert.Empty(t, s.Collect(now, maxAge))

	// Same 503 in different qualified scopes denotes two completions.
	cross := proto.CloneOf(scopes.ScopeMetrics[0])
	cross.Scope.Name = "io.opentelemetry.servlet-5.0"
	crossHist := cross.Metrics[0].GetHistogram()
	crossHist.DataPoints = crossHist.DataPoints[:1]
	crossHist.DataPoints[0].StartTimeUnixNano = uint64(now.Add(-time.Millisecond).UnixNano())
	p.Count++
	p.BucketCounts[0]++
	*p.Sum += .001
	observer := proto.CloneOf(cross)
	observer.Scope.Name = "other"
	detail := proto.CloneOf(cross)
	detail.Metrics[0].Name = "netdata.http.detail"
	scopes.ScopeMetrics = append(scopes.ScopeMetrics, cross, observer, detail)
	at(req, now)
	result, err := s.Ingest(fixtureInstance, req, now)
	require.Error(t, err)
	assert.Equal(t, Result{Accepted: 3, Rejected: 1}, result)
	got = s.Collect(now, maxAge)[0].Interval
	assert.Equal(t, httpTotals{Requests: 2, ServerErrors: 2}, got.httpTotals)
	assert.Nil(t, got.Duration)
	status := s.Snapshot(now, maxAge)[0].HTTP
	assert.Contains(t, status, "other HTTP servers are not counted")
	assert.Contains(t, status, "without response times")

	// A missing classification still contributes a request. Unchanged
	// Servlet history no longer affects timing.
	scopes.ScopeMetrics = scopes.ScopeMetrics[:2]
	unclassified := proto.CloneOf(p)
	unclassified.Attributes = nil
	unclassified.StartTimeUnixNano = uint64(now.Add(time.Millisecond).UnixNano())
	hist.DataPoints = append(hist.DataPoints, unclassified)
	now = now.Add(time.Second)
	at(req, now)
	_, err = s.Ingest(fixtureInstance, req, now)
	require.NoError(t, err)
	got = s.Collect(now, maxAge)[0].Interval
	assert.Equal(t, httpTotals{Requests: 2, Unclassified: 2}, got.httpTotals)
	require.NotNil(t, got.Duration)
	assert.Equal(t, 2.0, got.Duration.Count)
}

// The JVM takes the stamp of an export first and then collects the values. What begins in between starts after the stamp.
func TestStartDuringExport(t *testing.T) {
	req := readFixture(t)
	s := collectingStore(t, req)
	hist := req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram()
	first := proto.CloneOf(hist.DataPoints[0])
	first.Attributes[0].Value.Value = &commonv1.AnyValue_IntValue{IntValue: 500}
	hist.DataPoints = append(hist.DataPoints, first)
	now := observed.Add(time.Second)
	at(req, now)
	during := uint64(now.Add(2 * time.Millisecond).UnixNano())
	first.StartTimeUnixNano = during
	for _, m := range req.ResourceMetrics[0].ScopeMetrics[1].Metrics {
		m.GetGauge().DataPoints[0].StartTimeUnixNano = during
	}
	for _, requests := range []uint64{first.Count, 0} {
		_, err := s.Ingest(fixtureInstance, req, now.Add(10*time.Millisecond))
		require.NoError(t, err)
		rows := s.Collect(now.Add(100*time.Millisecond), maxAge)
		require.Len(t, rows, 1)
		require.NotNil(t, rows[0].Interval)
		assert.Equal(t, requests, rows[0].Interval.Requests)
		assert.Len(t, rows[0].PoolSamples, 1)
		now = now.Add(time.Second)
		at(req, now)
	}
}

// The build pins the agent. JVMs with earlier bundles keep running, so an update of
// the pin adds a version here and keeps the others.
func TestBundledAgentIsSupported(t *testing.T) {
	build, err := os.ReadFile("../../../../../../packaging/java/build-bundle.cmake")
	require.NoError(t, err)
	pin := regexp.MustCompile(`OpenTelemetry Java agent (\S+)\\n`).FindStringSubmatch(string(build))
	require.NotNil(t, pin)
	var versions []string
	for supported := range supportedInstrumentation {
		versions = append(versions, supported.version)
	}
	assert.Contains(t, versions, pin[1]+"-alpha")
}

func TestRejectHTTPWithoutAffectingPools(t *testing.T) {
	type observation struct {
		scope *metricsv1.ScopeMetrics
		hist  *metricsv1.Histogram
		point *metricsv1.HistogramDataPoint
	}
	for name, change := range map[string]func(observation){
		"version": func(o observation) {
			o.scope.Scope.Version = "2.32.0-alpha"
		},
		"schema": func(o observation) {
			o.scope.SchemaUrl = ""
		},
		"wrong unit": func(o observation) {
			o.scope.Metrics[0].Unit = "ms"
		},
		"wrong type": func(o observation) {
			o.scope.Metrics[0].Data = &metricsv1.Metric_Gauge{}
		},
		"delta": func(o observation) {
			o.hist.AggregationTemporality = metricsv1.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA
		},
		"missing stream": func(o observation) {
			o.hist.DataPoints = o.hist.DataPoints[:1]
		},
		"duplicate stream": func(o observation) {
			o.hist.DataPoints = append(o.hist.DataPoints, o.point)
		},
		"overlap": func(o observation) {
			o.point.StartTimeUnixNano++
		},
		"reversed": func(o observation) {
			o.point.StartTimeUnixNano = o.point.TimeUnixNano + 1
		},
		"new stream without start": func(o observation) {
			first := proto.CloneOf(o.point)
			first.Attributes[0].Value.Value = &commonv1.AnyValue_IntValue{IntValue: 500}
			first.StartTimeUnixNano = 0
			o.hist.DataPoints = append(o.hist.DataPoints, first)
		},
		"future": func(o observation) {
			o.point.TimeUnixNano++
		},
		"unaligned": func(o observation) {
			o.point.TimeUnixNano--
		},
		"drift": func(o observation) {
			o.point.ExplicitBounds[0] = .004
		},
		"broken mass": func(o observation) {
			o.point.BucketCounts[0]++
		},
		"mass overflow": func(o observation) {
			o.point.BucketCounts[0] = math.MaxUint64
			o.point.BucketCounts[1] = 8
		},
		"regress range": func(o observation) {
			o.point.BucketCounts[0]--
			o.point.BucketCounts[1]++
		},
		"regress count": func(o observation) {
			o.point.BucketCounts[0]--
			o.point.Count--
		},
		"regress sum": func(o observation) { *o.point.Sum = 0 },
		"flags":       func(o observation) { o.point.Flags = 1 },
		"invalid sum": func(o observation) {
			*o.point.Sum = math.NaN()
		},
		"invalid status": func(o observation) {
			o.point.Attributes[0].Value.Value = &commonv1.AnyValue_IntValue{IntValue: 600}
		},
		"duplicate key": func(o observation) {
			o.point.Attributes = append(o.point.Attributes, o.point.Attributes[0])
		},
		"route detail": func(o observation) {
			o.point.Attributes[0].Key = "http.route"
		},
		"SDK overflow": func(o observation) {
			o.point.Attributes[0].Key = "otel.metric.overflow"
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			req := readFixture(t)
			_, err := s.Ingest(fixtureInstance, req, observed)
			require.NoError(t, err)
			now := observed.Add(time.Second)
			at(req, now)
			scope := req.ResourceMetrics[0].ScopeMetrics[0]
			hist := scope.Metrics[0].GetHistogram()
			change(observation{scope: scope, hist: hist, point: hist.DataPoints[0]})
			result, err := s.Ingest(fixtureInstance, req, now)
			require.Error(t, err)
			assert.Positive(t, result.Rejected)
			assert.Equal(t, 5, result.Accepted)
			rows := s.Collect(now, maxAge)
			require.Len(t, rows, 1)
			assert.Nil(t, rows[0].Interval)
			assert.Len(t, rows[0].PoolSamples, 1)
		})
	}
}

func TestLateAndDisorderedSamplesCannotReplay(t *testing.T) {
	for name, test := range map[string]struct {
		offset time.Duration
		status string
	}{
		"prior export":   {offset: -time.Millisecond, status: "Skipped late data"},
		"clock rollback": {offset: time.Second, status: "Skipped invalid data"},
		"late delivery":  {offset: -maxDelay, status: "Skipped late data"},
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			req := readFixture(t)
			_, err := s.Ingest(fixtureInstance, req, observed)
			require.NoError(t, err)
			require.Len(t, s.Collect(observed, maxAge), 1)
			at(req, observed.Add(test.offset))
			_, err = s.Ingest(fixtureInstance, req, observed)
			require.Error(t, err)
			assert.Empty(t, s.Collect(observed, maxAge))
			status := s.Snapshot(observed, maxAge)[0]
			assert.Contains(t, status.HTTP, test.status)
			assert.Equal(t, test.status, status.Pools)
			now := observed.Add(time.Second)
			at(req, now)
			_, err = s.Ingest(fixtureInstance, req, now)
			require.NoError(t, err)
			assert.Empty(t, s.Collect(now.Add(maxDelay), maxAge), "a delayed collection cannot backfill a missed slot")
		})
	}
}
