// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
)

func TestCollectKeepsJitteredExportsTogether(t *testing.T) {
	s := admittedStore()
	req := readFixture(t)
	_, err := s.Ingest(fixtureInstance, req, observed)
	require.NoError(t, err)
	require.Len(t, s.Collect(observed, maxAge), 1)

	scopes := req.ResourceMetrics[0].ScopeMetrics
	p := scopes[0].Metrics[0].GetHistogram().DataPoints[0]
	p.Count++
	p.BucketCounts[0]++
	*p.Sum += .001
	waiting := scopes[1].Metrics[1].GetGauge().DataPoints[0]
	waiting.Value = &metricsv1.NumberDataPoint_AsInt{AsInt: 6}
	now := observed.Add(time.Second)
	at(req, now)
	_, err = s.Ingest(fixtureInstance, req, now)
	require.NoError(t, err)
	now = now.Add(900 * time.Millisecond)
	at(req, now)
	waiting.Value = &metricsv1.NumberDataPoint_AsInt{AsInt: 0}
	_, err = s.Ingest(fixtureInstance, req, now)
	require.NoError(t, err)

	busy := s.Collect(now, maxAge)
	require.Len(t, busy, 1)
	require.NotNil(t, busy[0].Interval)
	assert.Equal(t, httpTotals{Requests: 1, Errors: 1}, busy[0].Interval.httpTotals)
	require.Len(t, busy[0].PoolSamples, 1)
	assert.Equal(t, int64(6), busy[0].PoolSamples[0].Waiting)
	now = now.Add(time.Second)
	idle := s.Collect(now, maxAge)
	require.Len(t, idle, 1)
	require.NotNil(t, idle[0].Interval)
	assert.Equal(t, httpTotals{}, idle[0].Interval.httpTotals)
	require.Len(t, idle[0].PoolSamples, 1)
	assert.Zero(t, idle[0].PoolSamples[0].Waiting)
	assert.Empty(t, s.Collect(now, maxAge))
}

func TestCollectDeferredInterval(t *testing.T) {
	for name, tc := range map[string]struct {
		restore      bool
		delay, limit time.Duration
		wantFrames   int
	}{
		"behind pool baseline":    {delay: 350 * time.Millisecond, limit: maxAge, wantFrames: 2},
		"behind restore boundary": {restore: true, delay: 350 * time.Millisecond, limit: maxAge, wantFrames: 2},
		"extra tick exhausted":    {delay: 1300 * time.Millisecond, limit: maxAge, wantFrames: 0},
		"caller age limit":        {delay: 350 * time.Millisecond, limit: exportWindow, wantFrames: 1},
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			req := readFixture(t)
			baseline := req
			if tc.restore {
				s = New()
				s.Restore(fixtureInstance, fixtureApplication)
				baseline = httpOnly(t)
			}
			// A slow first delivery puts two exports before the first tick.
			_, err := s.Ingest(fixtureInstance, baseline, observed.Add(250*time.Millisecond))
			require.NoError(t, err)
			p := req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints[0]
			p.Count++
			p.BucketCounts[0]++
			*p.Sum += .001
			waiting := req.ResourceMetrics[0].ScopeMetrics[1].Metrics[1].GetGauge().DataPoints[0]
			waiting.Value = &metricsv1.NumberDataPoint_AsInt{AsInt: 6}
			send := func(n int) {
				t.Helper()
				when := observed.Add(time.Duration(n) * time.Second)
				at(req, when)
				_, err := s.Ingest(fixtureInstance, req, when.Add(10*time.Millisecond))
				require.NoError(t, err)
			}
			send(1)
			tick := observed.Add(1200 * time.Millisecond)
			rows := s.Collect(tick, tc.limit)
			require.Len(t, rows, 1)
			require.Nil(t, rows[0].Interval)
			assert.Equal(t, tc.restore, rows[0].HTTPBoundary)

			waiting.Value = &metricsv1.NumberDataPoint_AsInt{AsInt: 0}
			send(2)
			tick = tick.Add(time.Second + tc.delay)
			if tc.wantFrames == 2 {
				rows = s.Collect(tick, tc.limit)
				require.Len(t, rows, 1)
				require.NotNil(t, rows[0].Interval)
				assert.Equal(t, httpTotals{Requests: 1, Errors: 1}, rows[0].Interval.httpTotals)
				require.NotNil(t, rows[0].Interval.Duration)
				assert.Equal(t, float64(1), rows[0].Interval.Duration.Count)
				require.Len(t, rows[0].PoolSamples, 1)
				assert.Equal(t, int64(6), rows[0].PoolSamples[0].Waiting)
				tick = tick.Add(time.Second)
			}
			if tc.wantFrames == 0 {
				assert.Empty(t, s.Collect(tick, tc.limit))
				return
			}
			rows = s.Collect(tick, tc.limit)
			require.Len(t, rows, 1)
			require.NotNil(t, rows[0].Interval)
			assert.Equal(t, httpTotals{}, rows[0].Interval.httpTotals)
			require.Len(t, rows[0].PoolSamples, 1)
			assert.Zero(t, rows[0].PoolSamples[0].Waiting)
			assert.Empty(t, s.Collect(tick.Add(time.Second), tc.limit))
		})
	}
}

func TestCollectDoesNotJoinPartialExports(t *testing.T) {
	s := admittedStore()
	req := httpOnly(t)
	_, err := s.Ingest(fixtureInstance, req, observed)
	require.NoError(t, err)
	now := observed.Add(time.Second)
	at(req, now)
	_, err = s.Ingest(fixtureInstance, req, now)
	require.NoError(t, err)
	pools := readFixture(t)
	r := pools.ResourceMetrics[0]
	r.ScopeMetrics = r.ScopeMetrics[1:]
	// Equal timestamps alone do not identify a shared export.
	at(pools, now)
	_, err = s.Ingest(fixtureInstance, pools, now)
	require.NoError(t, err)
	_, err = s.Ingest(fixtureInstance, pools, now)
	require.Error(t, err)
	first := s.Collect(now, maxAge)
	require.Len(t, first, 1)
	assert.NotNil(t, first[0].Interval)
	assert.Empty(t, first[0].PoolSamples)
	second := s.Collect(now.Add(time.Second), maxAge)
	require.Len(t, second, 1)
	assert.Nil(t, second[0].Interval)
	assert.Len(t, second[0].PoolSamples, 1)
	assert.Empty(t, s.Collect(now, maxAge))
}

func TestNewBaselineRetainsCompletedInterval(t *testing.T) {
	s := admittedStore()
	_, err := s.Ingest(fixtureInstance, httpOnly(t), observed)
	require.NoError(t, err)
	req := readFixture(t)
	now := observed.Add(time.Second)
	at(req, now)
	first := req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints[0]
	first.Count++
	first.BucketCounts[0]++
	*first.Sum += .001
	_, err = s.Ingest(fixtureInstance, req, now)
	require.NoError(t, err)
	now = now.Add(time.Second)
	reset := httpOnly(t)
	at(reset, now)
	p := reset.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints[0]
	p.StartTimeUnixNano = uint64(now.Add(-time.Millisecond).UnixNano())
	_, err = s.Ingest(fixtureInstance, reset, now)
	require.NoError(t, err)
	rows := s.Collect(now, maxAge)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].Interval)
	assert.Equal(t, uint64(1), rows[0].Interval.Errors)
	assert.Len(t, rows[0].PoolSamples, 1)
	assert.Empty(t, s.Collect(now, maxAge))
}

func TestRestoredProducerFirstErrorSurvivesBoundary(t *testing.T) {
	s := New()
	s.Restore(fixtureInstance, fixtureApplication)
	assert.Empty(t, s.Collect(observed, maxAge))
	_, err := s.Ingest(fixtureInstance, httpOnly(t), observed)
	require.NoError(t, err)
	req := readFixture(t)
	now := observed.Add(time.Second)
	at(req, now)
	p := req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints[0]
	p.Count++
	p.BucketCounts[0]++
	*p.Sum += .001
	_, err = s.Ingest(fixtureInstance, req, now)
	require.NoError(t, err)
	rows := s.Collect(now, maxAge)
	require.Len(t, rows, 1)
	assert.True(t, rows[0].HTTPBoundary)
	assert.True(t, rows[0].PoolBoundary)
	assert.Nil(t, rows[0].Interval)
	// Another scan must not reset the recovered series.
	s.Restore(fixtureInstance, fixtureApplication)
	rows = s.Collect(now.Add(time.Second), maxAge)
	require.Len(t, rows, 1)
	assert.False(t, rows[0].HTTPBoundary)
	assert.False(t, rows[0].PoolBoundary)
	require.NotNil(t, rows[0].Interval)
	assert.Equal(t, uint64(1), rows[0].Interval.Errors)
	require.Len(t, rows[0].PoolSamples, 1)
	assert.Empty(t, s.Collect(now.Add(time.Second), maxAge))
}

func TestRestoreDefersBothPendingIntervals(t *testing.T) {
	s := New()
	s.Restore(fixtureInstance, fixtureApplication)
	req := httpOnly(t)
	for i := range 3 {
		when := observed.Add(time.Duration(i) * time.Second)
		at(req, when)
		p := req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints[0]
		p.Count += uint64(i)
		p.BucketCounts[0] += uint64(i)
		*p.Sum += float64(i) * .001
		_, err := s.Ingest(fixtureInstance, req, when)
		require.NoError(t, err)
	}
	rows := s.Collect(observed.Add(2200*time.Millisecond), maxAge)
	require.Len(t, rows, 1)
	require.True(t, rows[0].HTTPBoundary)
	assert.Nil(t, rows[0].Interval)

	// Both intervals were fresh at the boundary. Only the older one
	// has exceeded its extra tick when collection resumes.
	rows = s.Collect(observed.Add(3550*time.Millisecond), maxAge)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].Interval)
	assert.Equal(t, httpTotals{Requests: 2, Errors: 2}, rows[0].Interval.httpTotals)
	assert.Empty(t, s.Collect(observed.Add(4550*time.Millisecond), maxAge))
}

func TestFrameSignalExpiry(t *testing.T) {
	for name, tc := range map[string]struct {
		httpAge, poolAge   time.Duration
		wantHTTP, wantPool bool
	}{
		"late pool": {httpAge: time.Second, poolAge: exportWindow, wantHTTP: true},
		"late HTTP": {httpAge: exportWindow, poolAge: time.Second, wantPool: true},
		"both late": {httpAge: exportWindow, poolAge: exportWindow},
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			_, err := s.Ingest(fixtureInstance, httpOnly(t), observed)
			require.NoError(t, err)
			req := readFixture(t)
			now := observed.Add(2 * time.Second)
			at(req, now.Add(-tc.poolAge))
			for _, p := range req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints {
				p.TimeUnixNano = uint64(now.Add(-tc.httpAge).UnixNano())
			}
			_, err = s.Ingest(fixtureInstance, req, now.Add(-time.Second))
			require.NoError(t, err)
			rows := s.Collect(now, maxAge)
			if tc.wantHTTP || tc.wantPool {
				require.Len(t, rows, 1)
				assert.Equal(t, tc.wantHTTP, rows[0].Interval != nil)
				assert.Equal(t, tc.wantPool, len(rows[0].PoolSamples) == 1)
			} else {
				assert.Empty(t, rows)
			}
			assert.Empty(t, s.Collect(now.Add(-time.Second), maxAge))
		})
	}
}

func TestFrameBacklog(t *testing.T) {
	for name, cadence := range map[string]time.Duration{
		"expired head":       time.Second,
		"three fresh frames": time.Second / 2,
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			req := readFixture(t)
			now := observed
			for i := range 3 {
				now = observed.Add(time.Duration(i) * cadence)
				at(req, now)
				p := req.ResourceMetrics[0].ScopeMetrics[1].Metrics[1].GetGauge().DataPoints[0]
				p.Value = &metricsv1.NumberDataPoint_AsInt{AsInt: int64(i)}
				_, err := s.Ingest(fixtureInstance, req, now)
				require.NoError(t, err)
			}
			if cadence == time.Second {
				rows := s.Collect(now, maxAge)
				require.Len(t, rows, 1)
				require.NotNil(t, rows[0].Interval)
				require.Len(t, rows[0].PoolSamples, 1)
				assert.Equal(t, int64(1), rows[0].PoolSamples[0].Waiting)
				now = now.Add(time.Second)
			} else {
				status := s.Snapshot(now, maxAge)[0]
				assert.Contains(t, status.HTTP, "Skipped delayed data")
				assert.Contains(t, status.Pools, "Skipped delayed data")
			}
			rows := s.Collect(now, maxAge)
			require.Len(t, rows, 1)
			require.NotNil(t, rows[0].Interval)
			require.Len(t, rows[0].PoolSamples, 1)
			assert.Equal(t, int64(2), rows[0].PoolSamples[0].Waiting)
			assert.Empty(t, s.Collect(now, maxAge))
		})
	}
}
