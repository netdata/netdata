// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"encoding/csv"
	"math"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// delivery is an export with the number of requests since the first one. Times are relative to that one.
type delivery struct {
	made, arrived time.Duration
	requests      uint64
	restarted     bool
	// refused is set when the receiver rejects it.
	refused bool
}

// jvmFeed sends the exports of one JVM. Every response has status 503 and took 10 milliseconds.
type jvmFeed struct {
	store *Store
	req   *collectorv1.ExportMetricsServiceRequest
	first uint64
	sum   float64
}

func newJVMFeed(t *testing.T) *jvmFeed {
	t.Helper()
	req := readFixture(t)
	req.ResourceMetrics[0].ScopeMetrics = req.ResourceMetrics[0].ScopeMetrics[:2]
	p := req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints[0]
	return &jvmFeed{
		store: collectingStore(t, req),
		req:   req,
		first: p.Count,
		sum:   p.GetSum(),
	}
}

func (f *jvmFeed) deliver(d delivery) error {
	scopes := f.req.ResourceMetrics[0].ScopeMetrics
	p := scopes[0].Metrics[0].GetHistogram().DataPoints[0]
	at(f.req, observed.Add(d.made))
	p.Count = f.first + d.requests
	p.BucketCounts[0], p.BucketCounts[1] = f.first, d.requests
	*p.Sum = f.sum + .01*float64(d.requests)
	if d.restarted {
		p.StartTimeUnixNano = p.TimeUnixNano - 1
	}
	// The gauge says which export it is from.
	scopes[1].Metrics[1].GetGauge().DataPoints[0].Value = &metricsv1.NumberDataPoint_AsInt{AsInt: d.made.Milliseconds()}
	_, err := f.store.Ingest(fixtureInstance, f.req, observed.Add(d.arrived))
	return err
}

// second is what the charts show. A gap is NaN.
type second struct {
	requests, waiting float64
}

func (f *jvmFeed) collect(t *testing.T, at time.Duration) second {
	t.Helper()
	got := second{requests: math.NaN(), waiting: math.NaN()}
	for _, app := range f.store.Collect(observed.Add(at), maxAge) {
		if i := app.Interval; i != nil {
			got.requests = float64(i.Requests) / i.Seconds
			assert.Equal(t, i.Requests, i.ServerErrors)
			require.NotNil(t, i.Duration)
			assert.EqualValues(t, i.Requests, i.Duration.Count)
			assert.EqualValues(t, i.Requests, i.Duration.Buckets[1].CumulativeCount-i.Duration.Buckets[0].CumulativeCount)
			assert.InDelta(t, .01*i.Duration.Count, i.Duration.Sum, 1e-6)
		}
		for _, pool := range app.PoolSamples {
			got.waiting = float64(pool.Waiting)
		}
	}
	return got
}

// A chart shows a rate that is an average over the time between two exports, and a gap
// for every second about which no export told anything.
func TestLateExports(t *testing.T) {
	const s, ms = time.Second, time.Millisecond
	gap := math.NaN()
	for name, test := range map[string]struct {
		deliveries []delivery
		// want has the seconds after the first export. Each begins with its export, if one arrives in time.
		requests, waiting []float64
	}{
		"every second": {
			deliveries: []delivery{{made: 1 * s, requests: 4}, {made: 2 * s, requests: 4}, {made: 3 * s, requests: 10}},
			requests:   []float64{4, 0, 6, gap},
			waiting:    []float64{1000, 2000, 3000, gap},
		},
		"jitter": {
			deliveries: []delivery{{made: 1300 * ms, requests: 4}, {made: 2000 * ms, requests: 5}, {made: 3400 * ms, requests: 10}},
			requests:   []float64{4, 1, 5, gap},
			waiting:    []float64{1300, 2000, 3400, gap},
		},
		"one lost second": {
			deliveries: []delivery{{made: 1 * s, requests: 4}, {made: 3 * s, requests: 24}, {made: 4 * s, requests: 27}},
			requests:   []float64{4, gap, 10, 10, 3, gap},
			waiting:    []float64{1000, gap, gap, 3000, 4000, gap},
		},
		"ten seconds in one export": {
			deliveries: []delivery{{made: 1 * s, requests: 4}, {made: 11 * s, requests: 104}, {made: 12 * s, requests: 107}},
			requests:   []float64{4, gap, gap, gap, gap, gap, gap, gap, gap, gap, 10, 3, gap},
			waiting:    []float64{1000, gap, gap, gap, gap, gap, gap, gap, gap, gap, 11000, 12000, gap},
		},
		"the next one follows at once": {
			deliveries: []delivery{{made: 3 * s, requests: 30}, {made: 3100 * ms, requests: 33}, {made: 4 * s, requests: 40}},
			requests:   []float64{gap, gap, 10, 10, gap},
			waiting:    []float64{gap, gap, 3000, 4000, gap},
		},
		"short distances": {
			deliveries: []delivery{{made: 1 * s, requests: 4}, {made: 1400 * ms, requests: 6}, {made: 3 * s, requests: 24}},
			requests:   []float64{6, gap, 9, 9, gap},
			waiting:    []float64{1400, gap, gap, 3000, gap},
		},
		"a late export, and the next one in time": {
			deliveries: []delivery{
				{made: 1 * s, requests: 4},
				{made: 2800 * ms, requests: 22},
				{made: 3 * s, requests: 24},
				{made: 4 * s, requests: 27},
			},
			requests: []float64{4, gap, 10, 10, 3, gap},
			waiting:  []float64{1000, gap, gap, 3000, 4000, gap},
		},
		"a late export after a short distance": {
			deliveries: []delivery{
				{made: 1 * s, requests: 4},
				{made: 1600 * ms, arrived: 3100 * ms, requests: 10},
				{made: 3200 * ms, requests: 26},
				{made: 4200 * ms, requests: 30},
			},
			requests: []float64{4, gap, 11, 11, 4, gap},
			waiting:  []float64{1000, gap, gap, 3200, 4200, gap},
		},
		"two exports in one second": {
			deliveries: []delivery{
				{made: 1200 * ms, requests: 4},
				{made: 1600 * ms, arrived: 1700 * ms, requests: 10},
				{made: 2250 * ms, requests: 12},
			},
			requests: []float64{4, 8, gap},
			waiting:  []float64{1200, 2250, gap},
		},
		"two whole seconds that arrive together": {
			deliveries: []delivery{
				{made: 1100 * ms, arrived: 2400 * ms, requests: 4},
				{made: 2300 * ms, arrived: 2400 * ms, requests: 10},
			},
			requests: []float64{gap, 4, 6, gap},
			waiting:  []float64{gap, 1100, 2300, gap},
		},
		"a late export behind another one": {
			deliveries: []delivery{
				{made: 1 * s, arrived: 1900 * ms, requests: 4},
				{made: 2 * s, requests: 10},
				{made: 3800 * ms, requests: 28},
				{made: 4 * s, requests: 30},
				{made: 5 * s, requests: 33},
			},
			requests: []float64{gap, 4, 6, 10, 10, 3, gap},
			waiting:  []float64{gap, 1000, 2000, gap, 4000, 5000, gap},
		},
		"no rate from a part of a second": {
			deliveries: []delivery{
				{made: 1 * s, requests: 4},
				{made: 2 * s, requests: 4},
				{made: 2200 * ms, arrived: 2600 * ms, requests: 9},
				{made: 4 * s, requests: 13},
			},
			requests: []float64{4, 0, gap, 4.5, 4.5, gap},
			waiting:  []float64{1000, 2000, 2200, gap, 4000, gap},
		},
		"two seconds on the way": {
			deliveries: []delivery{{made: 1 * s, arrived: 3 * s, requests: 4}, {made: 4 * s, requests: 34}},
			requests:   []float64{gap, gap, 4, 10, gap},
			waiting:    []float64{gap, gap, 1000, 4000, gap},
		},
		"longer on the way": {
			deliveries: []delivery{{made: 1 * s, arrived: 3500 * ms, requests: 4, refused: true}, {made: 4 * s, requests: 40}},
			requests:   []float64{gap, gap, gap, 10, gap},
			waiting:    []float64{gap, gap, gap, 4000, gap},
		},
		"overtaken": {
			deliveries: []delivery{{made: 2 * s, requests: 8}, {made: 1 * s, arrived: 2100 * ms, requests: 4, refused: true}, {made: 3 * s, requests: 9}},
			requests:   []float64{gap, 4, 4, 1, gap},
			waiting:    []float64{gap, gap, 2000, 3000, gap},
		},
		"the JVM restarts": {
			deliveries: []delivery{{made: 1 * s, requests: 4}, {made: 3 * s, requests: 2, restarted: true}, {made: 4 * s, requests: 5}},
			requests:   []float64{4, gap, gap, 3, gap},
			waiting:    []float64{1000, gap, 3000, 4000, gap},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newJVMFeed(t)
			var got struct{ requests, waiting []float64 }
			deliveries := test.deliveries
			for i := range test.requests {
				tick := time.Duration(i+1)*s + 450*ms
				for len(deliveries) > 0 {
					d := deliveries[0]
					d.arrived = max(d.arrived, d.made)
					if d.arrived > tick {
						break
					}
					deliveries = deliveries[1:]
					assert.Equal(t, d.refused, f.deliver(d) != nil, "refused")
				}
				shown := f.collect(t, tick)
				got.requests, got.waiting = append(got.requests, shown.requests), append(got.waiting, shown.waiting)
			}
			assert.Empty(t, deliveries)
			assertSeconds(t, test.requests, got.requests, "requests")
			assertSeconds(t, test.waiting, got.waiting, "waiting")
		})
	}
}

// A silence of a minute ends the counting. The alert for server errors looks back as far.
func TestLongestAverage(t *testing.T) {
	for distance, counted := range map[time.Duration]bool{
		maxDistance - time.Millisecond: true,
		maxDistance:                    false,
	} {
		t.Run(distance.String(), func(t *testing.T) {
			f := newJVMFeed(t)
			require.NoError(t, f.deliver(delivery{made: distance, arrived: distance, requests: 600}))
			got := f.collect(t, distance)
			assert.EqualValues(t, distance.Milliseconds(), got.waiting)
			if counted {
				assert.InDelta(t, 10, got.requests, .001)
			} else {
				assert.True(t, math.IsNaN(got.requests), got.requests)
			}
			next := distance + time.Second
			require.NoError(t, f.deliver(delivery{made: next, arrived: next, requests: 603}))
			assert.Equal(t, 3., f.collect(t, next).requests)
		})
	}
}

// Collections that have not run lose no request, but nothing is shown long after its time.
func TestMissedCollections(t *testing.T) {
	const s = time.Second
	t.Run("the second half of two seconds", func(t *testing.T) {
		f := newJVMFeed(t)
		require.NoError(t, f.deliver(delivery{made: 2 * s, arrived: 2 * s, requests: 20}))
		assert.Equal(t, 10., f.collect(t, 2*s).requests)
		assert.True(t, math.IsNaN(f.collect(t, 5*s).requests))
	})
	t.Run("a long distance joins no other", func(t *testing.T) {
		f := newJVMFeed(t)
		require.NoError(t, f.deliver(delivery{made: 50 * s, arrived: 50 * s, requests: 50}))
		assert.True(t, math.IsNaN(f.collect(t, 53*s).requests))
		require.NoError(t, f.deliver(delivery{made: 100 * s, arrived: 100 * s, requests: 250}))
		assert.Equal(t, 4., f.collect(t, 100*s).requests)
	})
	t.Run("a late one while an export waits", func(t *testing.T) {
		f := newJVMFeed(t)
		send := func(second time.Duration, requests uint64) {
			t.Helper()
			require.NoError(t, f.deliver(delivery{made: second * s, arrived: second * s, requests: requests}))
		}
		send(1, 1)
		send(2, 3)
		assert.Equal(t, 1., f.collect(t, 2400*time.Millisecond).requests)
		send(3, 6)
		send(4, 10)
		assert.Equal(t, 2., f.collect(t, 4010*time.Millisecond).requests, "late by more than half a second")
		assert.Equal(t, 3., f.collect(t, 4400*time.Millisecond).requests)
		send(5, 15)
		assert.Equal(t, 4., f.collect(t, 5400*time.Millisecond).requests)
	})
	t.Run("a late one while two seconds wait", func(t *testing.T) {
		f := newJVMFeed(t)
		require.NoError(t, f.deliver(delivery{made: 2 * s, arrived: 2 * s, requests: 20}))
		require.NoError(t, f.deliver(delivery{made: 3 * s, arrived: 3 * s, requests: 27}))
		for i, want := range []float64{10, 10, 7} {
			assert.Equal(t, want, f.collect(t, 3010*time.Millisecond+time.Duration(i)*s).requests, i)
		}
	})
	t.Run("all waiting exports are too old", func(t *testing.T) {
		f := newJVMFeed(t)
		for i := range time.Duration(3) {
			made := (i + 1) * s
			require.NoError(t, f.deliver(delivery{made: made, arrived: made, requests: uint64(i)}))
		}
		assert.True(t, math.IsNaN(f.collect(t, 6*s).requests))
		require.NoError(t, f.deliver(delivery{made: 7 * s, arrived: 7 * s, requests: 70}))
		assert.InDelta(t, 10, f.collect(t, 7*s).requests, 1e-9)
	})
	t.Run("a restart in between", func(t *testing.T) {
		f := newJVMFeed(t)
		for _, d := range []delivery{
			{made: 1 * s, requests: 100},
			{made: 2 * s, requests: 1, restarted: true},
			{made: 3 * s, requests: 3},
			{made: 4 * s, requests: 7},
		} {
			d.arrived = d.made
			require.NoError(t, f.deliver(d))
		}
		assert.Equal(t, 2., f.collect(t, 4*s).requests)
		assert.Equal(t, 4., f.collect(t, 5*s).requests)
	})
}

// Two growths joined are the same as one growth over the whole time.
func TestJoinedGrowth(t *testing.T) {
	start := uint64(observed.UnixNano())
	export := func(second uint64, counts map[stream]uint64) httpExport {
		e := httpExport{
			points: make(map[stream]cumulative),
			stamp:  start + second*uint64(time.Second),
		}
		for k, count := range counts {
			c := cumulative{
				start: start - 1,
				count: count,
				sum:   float64(count),
			}
			c.buckets[k.status/100] = count
			e.points[k] = c
		}
		return e
	}
	for name, servlet := range map[string]bool{"Tomcat": false, "with Servlet": true} {
		t.Run(name, func(t *testing.T) {
			var exports []httpExport
			for i := range uint64(3) {
				counts := make(map[stream]uint64)
				for _, status := range []int64{0, 200, 404, 503} {
					counts[stream{status: status}] = i * uint64(status+1)
				}
				if servlet {
					counts[stream{servlet: true, status: 200}] = min(i, 1)
				}
				exports = append(exports, export(i, counts))
			}
			first, _, ok := exports[1].compare(exports[0])
			require.True(t, ok)
			second, _, ok := exports[2].compare(exports[1])
			require.True(t, ok)
			whole, _, ok := exports[2].compare(exports[0])
			require.True(t, ok)
			assert.Equal(t, whole.totals, first.join(second).totals)
			assert.Equal(t, whole.interval(2), first.join(second).interval(2))
			assert.Equal(t, servlet, whole.interval(2).Duration == nil)
		})
	}
}

func TestResponseClasses(t *testing.T) {
	for status, want := range map[int64]httpTotals{
		0:   {Requests: 2, Unclassified: 2},
		200: {Requests: 2},
		399: {Requests: 2},
		400: {Requests: 2, ClientErrors: 2},
		499: {Requests: 2, ClientErrors: 2},
		500: {Requests: 2, ServerErrors: 2},
		599: {Requests: 2, ServerErrors: 2},
	} {
		var got httpTotals
		got.add(status, 2)
		assert.Equal(t, want, got, status)
	}
}

// The file has the exports of an application with 5 % of a CPU that gets 25 requests a second and answers 5.
func TestExportsOfStarvedApplication(t *testing.T) {
	file, err := os.Open("testdata/starved.csv")
	require.NoError(t, err)
	defer file.Close()
	rows, err := csv.NewReader(file).ReadAll()
	require.NoError(t, err)
	var deliveries []delivery
	var fastest float64
	for i, row := range rows[1:] {
		var n [3]int
		for column := range n {
			n[column], err = strconv.Atoi(row[column])
			require.NoError(t, err)
		}
		d := delivery{
			made:     time.Duration(n[0]) * time.Millisecond,
			arrived:  time.Duration(n[1]) * time.Millisecond,
			requests: uint64(n[2]),
		}
		if i > 0 {
			previous := deliveries[i-1]
			fastest = max(fastest, float64(d.requests-previous.requests)/(d.made-previous.made).Seconds())
		}
		deliveries = append(deliveries, d)
	}
	f := newJVMFeed(t)
	last := deliveries[len(deliveries)-1]
	next, seconds, before := 1, 0, time.Duration(0)
	var area float64
	for tick := 900 * time.Millisecond; tick < last.arrived+3*time.Second; tick += time.Second {
		for ; next < len(deliveries) && deliveries[next].arrived <= tick; next++ {
			_ = f.deliver(deliveries[next])
		}
		got := f.collect(t, tick).requests
		if math.IsNaN(got) {
			continue
		}
		assert.Less(t, tick-deliveries[next-1].arrived, 2*time.Second, "a value without a new export")
		assert.LessOrEqual(t, got, fastest, "a peak that no export has")
		area += got * (tick - before).Seconds()
		seconds, before = seconds+1, tick
	}
	assert.GreaterOrEqual(t, seconds, len(rows)*3/4, "most exports are visible")
	assert.InEpsilon(t, float64(last.requests), area, .1, "the averages belong to the time before them")
}

func assertSeconds(t *testing.T, want, got []float64, name string) {
	t.Helper()
	require.Len(t, got, len(want))
	for i := range want {
		assert.InDelta(t, want[i], got[i], 1e-9, "%s in second %d of %v", name, i+1, got)
	}
}
