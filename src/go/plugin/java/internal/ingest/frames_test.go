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
	assert.Equal(t, httpTotals{Requests: 1, ServerErrors: 1}, busy[0].Interval.httpTotals)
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

// Two exports that follow each other closely are shown as one, but not across a new baseline.
func TestShortDistanceAfterBaseline(t *testing.T) {
	s := admittedStore()
	req := httpOnly(t)
	p := req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints[0]
	send := func(after time.Duration, requests uint64) {
		t.Helper()
		p.Count += requests
		p.BucketCounts[0] += requests
		*p.Sum += .001 * float64(requests)
		at(req, observed.Add(after))
		_, err := s.Ingest(fixtureInstance, req, observed.Add(after))
		require.NoError(t, err)
	}
	collect := func(after time.Duration) *Interval {
		t.Helper()
		apps := s.Collect(observed.Add(after), maxAge)
		require.Len(t, apps, 1)
		return apps[0].Interval
	}
	send(0, 0)
	collect(0)
	send(time.Second, 100)
	p.StartTimeUnixNano = uint64(observed.Add(1050 * time.Millisecond).UnixNano())
	send(1100*time.Millisecond, 1)
	send(1400*time.Millisecond, 2)
	complete := collect(1450 * time.Millisecond)
	require.NotNil(t, complete)
	assert.EqualValues(t, 100, complete.Requests)
	send(2400*time.Millisecond, 10)
	next := collect(2450 * time.Millisecond)
	require.NotNil(t, next)
	assert.EqualValues(t, 12, next.Requests)
}

func TestCollectDeferredInterval(t *testing.T) {
	for name, tc := range map[string]struct {
		httpOnly bool
		delay    time.Duration
		joined   bool
	}{
		"behind pool baseline": {delay: 350 * time.Millisecond},
		"behind boundary":      {httpOnly: true, delay: 350 * time.Millisecond},
		"too late for its own second": {
			delay:  1300 * time.Millisecond,
			joined: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := admittedStore()
			req := readFixture(t)
			baseline := req
			if tc.httpOnly {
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
			rows := s.Collect(tick, maxAge)
			require.Len(t, rows, 1)
			require.Nil(t, rows[0].Interval)
			assert.True(t, rows[0].HTTPBoundary)

			waiting.Value = &metricsv1.NumberDataPoint_AsInt{AsInt: 0}
			send(2)
			tick = tick.Add(time.Second + tc.delay)
			want := Interval{
				httpTotals: httpTotals{Requests: 1, ServerErrors: 1},
				Seconds:    2,
			}
			if !tc.joined {
				rows = s.Collect(tick, maxAge)
				require.Len(t, rows, 1)
				require.NotNil(t, rows[0].Interval)
				assert.Equal(t, httpTotals{Requests: 1, ServerErrors: 1}, rows[0].Interval.httpTotals)
				require.NotNil(t, rows[0].Interval.Duration)
				assert.Equal(t, float64(1), rows[0].Interval.Duration.Count)
				require.Len(t, rows[0].PoolSamples, 1)
				assert.Equal(t, int64(6), rows[0].PoolSamples[0].Waiting)
				tick = tick.Add(time.Second)
				want = Interval{Seconds: 1}
			}
			rows = s.Collect(tick, maxAge)
			require.Len(t, rows, 1)
			require.NotNil(t, rows[0].Interval)
			assert.Equal(t, want.httpTotals, rows[0].Interval.httpTotals)
			assert.Equal(t, want.Seconds, rows[0].Interval.Seconds)
			require.Len(t, rows[0].PoolSamples, 1)
			assert.Zero(t, rows[0].PoolSamples[0].Waiting)
			assert.Empty(t, s.Collect(tick.Add(time.Second), maxAge))
		})
	}
}

func TestCollectDoesNotJoinPartialExports(t *testing.T) {
	req := httpOnly(t)
	s := collectingStore(t, req)
	now := observed.Add(time.Second)
	at(req, now)
	_, err := s.Ingest(fixtureInstance, req, now)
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
	s := collectingStore(t, httpOnly(t))
	req := readFixture(t)
	now := observed.Add(time.Second)
	at(req, now)
	first := req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints[0]
	first.Count++
	first.BucketCounts[0]++
	*first.Sum += .001
	_, err := s.Ingest(fixtureInstance, req, now)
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
	assert.Equal(t, uint64(1), rows[0].Interval.ServerErrors)
	assert.Len(t, rows[0].PoolSamples, 1)
	assert.Empty(t, s.Collect(now, maxAge))
}

func TestFirstErrorSurvivesBoundary(t *testing.T) {
	s := admittedStore()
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
	assert.Len(t, rows[0].PoolSamples, 1, "the pool is announced, so it loses no second either")
	assert.Nil(t, rows[0].Interval)
	// Another scan must not reset the recovered series.
	s.Admit(fixtureInstance, fixtureApplication)
	rows = s.Collect(now.Add(time.Second), maxAge)
	require.Len(t, rows, 1)
	assert.False(t, rows[0].HTTPBoundary)
	require.NotNil(t, rows[0].Interval)
	assert.Equal(t, uint64(1), rows[0].Interval.ServerErrors)
	require.Len(t, rows[0].PoolSamples, 1)
	assert.Empty(t, s.Collect(now.Add(time.Second), maxAge))
}

func TestBoundaryDefersBothPendingIntervals(t *testing.T) {
	s := admittedStore()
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

	// Both intervals were fresh at the boundary. The older one is too late
	// when collection resumes, so it is a part of the next one.
	rows = s.Collect(observed.Add(3550*time.Millisecond), maxAge)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].Interval)
	assert.Equal(t, httpTotals{Requests: 3, ServerErrors: 3}, rows[0].Interval.httpTotals)
	assert.Equal(t, 2., rows[0].Interval.Seconds)
	assert.Empty(t, s.Collect(observed.Add(4550*time.Millisecond), maxAge))
}

func TestFrameSignalExpiry(t *testing.T) {
	for name, tc := range map[string]struct {
		httpAge, poolAge   time.Duration
		wantHTTP, wantPool bool
	}{
		"late pool": {httpAge: time.Second, poolAge: maxDelay, wantHTTP: true},
		"late HTTP": {httpAge: maxDelay, poolAge: time.Second, wantPool: true},
		"both late": {httpAge: maxDelay, poolAge: maxDelay},
	} {
		t.Run(name, func(t *testing.T) {
			s := collectingStore(t, httpOnly(t))
			req := readFixture(t)
			now := observed.Add(3600 * time.Millisecond)
			at(req, now.Add(-tc.poolAge))
			for _, p := range req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints {
				p.TimeUnixNano = uint64(now.Add(-tc.httpAge).UnixNano())
			}
			_, err := s.Ingest(fixtureInstance, req, now.Add(-time.Second))
			require.NoError(t, err)
			rows := s.Collect(now, maxAge)
			if tc.wantHTTP || tc.wantPool {
				require.Len(t, rows, 1)
				assert.Equal(t, tc.wantHTTP, rows[0].Interval != nil)
				assert.Equal(t, tc.wantPool, len(rows[0].PoolSamples) == 1)
			} else {
				assert.Empty(t, rows)
			}
			assert.Empty(t, s.Collect(now.Add(time.Second), maxAge))
		})
	}
}

func TestFrameBacklog(t *testing.T) {
	for name, test := range map[string]struct {
		cadence time.Duration
		// waiting has the gauges that are left. Each export has its number, beginning with 0.
		waiting []int64
	}{
		"collections have not run": {cadence: time.Second, waiting: []int64{1, 2, 3}},
		"exports come too fast":    {cadence: time.Second / 2, waiting: []int64{1, 2}},
	} {
		t.Run(name, func(t *testing.T) {
			req := readFixture(t)
			s := collectingStore(t, req)
			now := observed
			exports := len(test.waiting) + 1
			for i := range exports {
				now = observed.Add(time.Duration(i+1) * test.cadence)
				at(req, now)
				p := req.ResourceMetrics[0].ScopeMetrics[1].Metrics[1].GetGauge().DataPoints[0]
				p.Value = &metricsv1.NumberDataPoint_AsInt{AsInt: int64(i)}
				responses := req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints[0]
				responses.Count++
				responses.BucketCounts[0]++
				*responses.Sum += .001
				_, err := s.Ingest(fixtureInstance, req, now)
				require.NoError(t, err)
			}
			assert.Len(t, s.apps[fixtureInstance].pending, len(test.waiting))
			var requests uint64
			for _, waiting := range test.waiting {
				rows := s.Collect(now, maxAge)
				require.Len(t, rows, 1)
				require.NotNil(t, rows[0].Interval)
				require.Len(t, rows[0].PoolSamples, 1)
				assert.Equal(t, waiting, rows[0].PoolSamples[0].Waiting)
				requests += rows[0].Interval.Requests
				now = now.Add(100 * time.Millisecond)
			}
			assert.EqualValues(t, exports, requests, "no request gets lost")
			assert.Empty(t, s.Collect(now, maxAge))
		})
	}
}
