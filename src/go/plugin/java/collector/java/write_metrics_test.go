// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

const testJVM = "checkout-1a2b3c4d"

// chartTest feeds the collector with the exports of JVMs that all have the same charts,
// like the JVMs that follow each other in one service.
type chartTest struct {
	*testing.T
	c       *Collector
	engine  *chartengine.Engine
	ingress *ingest.Store
	now     time.Time
	export  *collectorv1.ExportMetricsServiceRequest
	// ended has the JVMs whose monitoring has ended since the last cycle.
	ended []string
	// charts has the existing charts by ID, and created counts how many have begun.
	charts  map[string]chartengine.CreateChartAction
	created int
}

func newChartTest(t *testing.T) *chartTest {
	t.Helper()
	c := New(nil)
	ct := &chartTest{
		T:       t,
		c:       c,
		engine:  collecttest.NewChartEngine(t, c),
		ingress: ingest.New(),
		now:     time.Unix(1791540100, 0),
		export:  readExport(t),
		charts:  make(map[string]chartengine.CreateChartAction),
	}
	ct.ingress.Admit(testInstance, testApplication)
	return ct
}

// values has the values of a cycle by context and dimension. A gap is nil.
type values map[string]map[string]any

// tick runs the next cycle one second after the last one.
func (ct *chartTest) tick() values {
	ct.Helper()
	managed, ok := metrix.AsCycleManagedStore(ct.c.store)
	require.True(ct, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	var exports []host.Export
	for _, app := range ct.ingress.Collect(ct.now, host.SourceMaxAge) {
		exports = append(exports, host.Export{
			Application: app,
			JVM:         testJVM,
			Service:     "checkout.service",
		})
	}
	ct.c.metrics.forget(ct.ended)
	ct.c.metrics.writeCycle(exports)
	require.NoError(ct, cycle.CommitCycleSuccess())
	attempt, err := ct.engine.PreparePlan(ct.c.store.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(ct, err)
	got := make(values)
	for _, action := range attempt.Plan().Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			ct.charts[a.ChartID] = a
			ct.created++
		case chartengine.RemoveChartAction:
			delete(ct.charts, a.ChartID)
		case chartengine.UpdateChartAction:
			dimensions := make(map[string]any)
			for _, d := range a.Values {
				switch {
				case d.IsEmpty:
					dimensions[d.Name] = nil
				case d.IsFloat:
					dimensions[d.Name] = d.Float64
				default:
					dimensions[d.Name] = float64(d.Int64)
				}
			}
			got[ct.charts[a.ChartID].Meta.Context] = dimensions
		}
	}
	require.NoError(ct, attempt.Commit())
	ct.now = ct.now.Add(time.Second)

	var contexts []string
	for context := range got {
		contexts = append(contexts, context)
	}
	var offered []string
	for _, jvm := range ct.c.metrics.contexts() {
		offered = append(offered, jvm...)
	}
	if len(ct.ended) == 0 {
		assert.ElementsMatch(ct, contexts, offered, "the Function offers the charts that exist")
	} else {
		assert.Subset(ct, contexts, offered, "a chart can get its last value after its JVM")
	}
	ct.ended = nil
	return got
}

// send delivers an export and runs the next cycle.
func (ct *chartTest) send(instance string) values {
	ct.Helper()
	fakehost.StampExport(ct.export, ct.now)
	_, err := ct.ingress.Ingest(instance, ct.export, ct.now)
	require.NoError(ct, err)
	return ct.tick()
}

func (ct *chartTest) scopes() []*metricsv1.ScopeMetrics {
	return ct.export.ResourceMetrics[0].ScopeMetrics
}

// failed counts a response with status 503 that took 20.5 milliseconds.
func (ct *chartTest) failed() {
	p := ct.scopes()[0].Metrics[0].GetHistogram().DataPoints[0]
	p.Count++
	p.BucketCounts[2]++
	*p.Sum += .0205
}

// slow counts a response with status 503 that took 12 seconds, longer than the last limit of the histogram.
func (ct *chartTest) slow() {
	p := ct.scopes()[0].Metrics[0].GetHistogram().DataPoints[0]
	p.Count++
	p.BucketCounts[len(p.BucketCounts)-1]++
	*p.Sum += 12
}

// setPool changes an attribute of the only pool.
func (ct *chartTest) setPool(key, value string) {
	for _, metric := range ct.scopes()[1].Metrics {
		if key == "pool.name" && metric.Name != "netdata.hikari.limit" {
			continue
		}
		for _, point := range metric.GetGauge().DataPoints {
			var attribute *commonv1.KeyValue
			for _, a := range point.Attributes {
				if a.Key == key {
					attribute = a
				}
			}
			if attribute == nil {
				attribute = &commonv1.KeyValue{Key: key}
				point.Attributes = append(point.Attributes, attribute)
			}
			attribute.Value = &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: value}}
		}
	}
}

// noStatus counts two responses without a status code.
func (ct *chartTest) noStatus() { ct.firstResponses(nil, 2) }

// refused counts the first responses with status 404.
func (ct *chartTest) refused(responses uint64) {
	status := proto.CloneOf(ct.scopes()[0].Metrics[0].GetHistogram().DataPoints[0].Attributes[0])
	status.Value = &commonv1.AnyValue{Value: &commonv1.AnyValue_IntValue{IntValue: 404}}
	ct.firstResponses([]*commonv1.KeyValue{status}, responses)
}

func (ct *chartTest) firstResponses(attributes []*commonv1.KeyValue, responses uint64) {
	h := ct.scopes()[0].Metrics[0].GetHistogram()
	first := proto.CloneOf(h.DataPoints[0])
	first.Attributes = attributes
	first.StartTimeUnixNano = uint64(ct.now.Add(-time.Millisecond).UnixNano())
	first.BucketCounts = make([]uint64, len(first.BucketCounts))
	first.Count, first.BucketCounts[0], first.Sum = responses, responses, proto.Float64(.001*float64(responses))
	h.DataPoints = append(h.DataPoints, first)
}

// setActive reports the requests in progress, as the current version of the agent does.
func (ct *chartTest) setActive(requests int64) {
	const name = "netdata.http.active"
	scope := ct.scopes()[0]
	scope.Metrics = slices.DeleteFunc(scope.Metrics, func(m *metricsv1.Metric) bool { return m.Name == name })
	scope.Metrics = append(scope.Metrics, &metricsv1.Metric{
		Name: name,
		Unit: "{requests}",
		Data: &metricsv1.Metric_Sum{
			Sum: &metricsv1.Sum{
				AggregationTemporality: metricsv1.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
				DataPoints: []*metricsv1.NumberDataPoint{{
					Value: &metricsv1.NumberDataPoint_AsInt{AsInt: requests},
				}},
			},
		},
	})
}

// end stops the monitoring of a JVM. The next cycle learns about it.
func (ct *chartTest) end(instance string) {
	ct.ingress.Remove(instance)
	ct.ended = append(ct.ended, instance)
}

// assertGaps checks that each existing chart got a second without values.
func (ct *chartTest) assertGaps(got values, msg ...any) {
	ct.Helper()
	require.NotEmpty(ct, ct.charts)
	assert.Len(ct, got, len(ct.charts), msg...)
	for context, dimensions := range got {
		assertGap(ct, dimensions, append([]any{context}, msg...)...)
	}
}

func assertGap(t testing.TB, dimensions map[string]any, msg ...any) {
	t.Helper()
	assert.NotEmpty(t, dimensions, msg...)
	for _, value := range dimensions {
		assert.Nil(t, value, msg...)
	}
}

// assertOneFailure checks the values of a second with one call of failed.
func assertOneFailure(t *testing.T, got values) {
	t.Helper()
	assert.Equal(t, 1., got["java.http_requests"]["requests"])
	assert.Equal(t, 1., got["java.http_server_errors"]["5xx"])
	assert.Equal(t, 0., got["java.http_client_errors"]["4xx"])
	assert.InDelta(t, 20.5, got["java.http_latency"]["average"], 1e-9)
	assert.InDelta(t, 20.5, got["java.http_latency"]["95th percentile"], 1e-9)
	assert.Contains(t, got["java.http_request_duration"], "0.025")
	for bound, requests := range got["java.http_request_duration"] {
		want := 0.
		if bound == "0.025" {
			want = 1
		}
		assert.Equal(t, want, requests, bound)
	}
	assertOpenPool(t, got)
}

// assertOpenPool checks the values of the pool in the recorded export.
func assertOpenPool(t *testing.T, got values) {
	t.Helper()
	assert.Equal(t, 3., got["java.pool_connections"]["active"])
	assert.Equal(t, 7., got["java.pool_connections"]["idle"])
	assert.Equal(t, 10., got["java.pool_connections"]["limit"])
	assert.Equal(t, 0., got["java.pool_pending_requests"]["waiting"])
}

func TestIntervalCharts(t *testing.T) {
	ct := newChartTest(t)
	ct.setPool("pool.name", "orders")
	ct.assertGaps(ct.send(testInstance), "the charts can continue earlier ones")
	created := ct.created
	ct.failed()
	assertOneFailure(t, ct.send(testInstance))
	for _, chart := range ct.charts {
		labels := map[string]string{
			"application":  testApplication,
			"service_name": "checkout.service",
			"jvm":          testJVM,
		}
		if strings.HasPrefix(chart.Meta.Context, "java.pool_") {
			labels["pool"] = "orders"
		}
		assert.Equal(t, labels, chart.Labels, chart.Meta.Context)
	}

	idle := ct.send(testInstance)
	assert.Equal(t, map[string]any{"requests": 0.}, idle["java.http_requests"], "a measured zero")
	assert.Equal(t, map[string]any{"5xx": 0.}, idle["java.http_server_errors"])
	assert.Equal(t, map[string]any{"4xx": 0.}, idle["java.http_client_errors"])
	assertGap(t, idle["java.http_latency"], "no request has no duration")

	// Silence alone lets the Agent interpolate the missing seconds on recovery.
	for range 12 {
		ct.assertGaps(ct.tick())
	}
	assert.Equal(t, created, ct.created, "all charts have stayed")
	ct.end(testInstance)
	for range 12 {
		assert.Empty(t, ct.tick())
	}
	assert.Empty(t, ct.charts)
	series := 0
	ct.c.store.Read(metrix.ReadRaw()).ForEachSeries(func(string, metrix.LabelView, metrix.SampleValue) { series++ })
	assert.Zero(t, series, "retired series leave the store")
}

// The next JVM of a service writes the same charts. The seconds between the two stay empty.
func TestChartsContinueWithTheNextJVM(t *testing.T) {
	const next = "8388609:12345"
	for name, pause := range map[string]int{"at once": 0, "a few seconds later": 3, "after the charts have ended": 20} {
		t.Run(name, func(t *testing.T) {
			ct := newChartTest(t)
			ct.setPool("pool.name", "orders")
			ct.send(testInstance)
			ct.failed()
			ct.send(testInstance)
			before := make(map[string]map[string]string)
			for id, chart := range ct.charts {
				before[id] = chart.Labels
			}

			ct.end(testInstance)
			for range pause {
				assert.Empty(t, ct.tick())
			}
			ct.export = readExport(t)
			ct.setPool("pool.name", "orders")
			ct.setPool("pool.id", "aaaaaaaa-d701-44b5-b3fd-51bba1efa402")
			ct.ingress.Admit(next, testApplication)
			ct.assertGaps(ct.send(next))
			ct.failed()
			assertOneFailure(t, ct.send(next))
			after := make(map[string]map[string]string)
			for id, chart := range ct.charts {
				after[id] = chart.Labels
			}
			assert.Equal(t, before, after)
		})
	}
}

// Such responses are rare, so their chart exists only after the first one. It must not
// hide it in the gap at the start.
func TestResponsesWithoutStatusCode(t *testing.T) {
	const context = "java.http_unclassified_responses"
	ct := newChartTest(t)
	ct.send(testInstance)
	ct.failed()
	assert.NotContains(t, ct.send(testInstance), context)

	ct.noStatus()
	ct.failed()
	got := ct.send(testInstance)
	assert.Equal(t, map[string]any{"requests": 3.}, got["java.http_requests"])
	for context, status := range map[string]string{
		"java.http_server_errors": "5xx",
		"java.http_client_errors": "4xx",
	} {
		assert.Equal(t, map[string]any{status: nil}, got[context], "an unknown status is not a measured zero")
	}
	assert.Equal(t, map[string]any{"unclassified": nil}, got[context])

	got = ct.send(testInstance)
	assert.Equal(t, map[string]any{"5xx": 0.}, got["java.http_server_errors"])
	assert.Equal(t, map[string]any{"unclassified": 2.}, got[context])
	assert.Equal(t, map[string]any{"unclassified": 0.}, ct.tick()[context])
	assert.Equal(t, map[string]any{"unclassified": nil}, ct.tick()[context], "nothing arrived in the previous second")
}

func TestRefusedRequests(t *testing.T) {
	ct := newChartTest(t)
	ct.send(testInstance)
	ct.refused(3)
	ct.failed()
	got := ct.send(testInstance)
	assert.Equal(t, map[string]any{"requests": 4.}, got["java.http_requests"])
	assert.Equal(t, map[string]any{"4xx": 3.}, got["java.http_client_errors"])
	assert.Equal(t, map[string]any{"5xx": 1.}, got["java.http_server_errors"], "not a server error")
}

func TestRequestsInProgress(t *testing.T) {
	const context = "java.http_active_requests"
	ct := newChartTest(t)
	ct.setActive(80)
	assertGap(t, ct.send(testInstance)[context], "the chart can continue an earlier one")
	assert.Equal(t, map[string]any{"in progress": 80.}, ct.send(testInstance)[context])
	ct.setActive(0)
	assert.Equal(t, map[string]any{"in progress": 0.}, ct.send(testInstance)[context])
	assertGap(t, ct.tick()[context], "no export tells their number")

	// The first requests can hang before any response exists.
	ct = newChartTest(t)
	ct.setActive(80)
	scope := ct.scopes()[0]
	scope.Metrics = scope.Metrics[1:]
	ct.export.ResourceMetrics[0].ScopeMetrics = ct.scopes()[:1]
	ct.send(testInstance)
	assert.Equal(t, values{context: {"in progress": 80.}}, ct.send(testInstance))

	ct = newChartTest(t)
	for range 3 {
		assert.NotContains(t, ct.send(testInstance), context, "an earlier version of the agent doesn't report them")
	}
}

// An application without enough CPU exports late. The charts show the average rate since the
// last export and not all requests at once.
func TestLateExport(t *testing.T) {
	ct := newChartTest(t)
	ct.setActive(7)
	ct.send(testInstance)
	ct.send(testInstance)
	for range 9 {
		ct.assertGaps(ct.tick())
	}
	for range 5 {
		ct.failed()
	}
	ct.refused(20)
	ct.slow()
	got := ct.send(testInstance)
	assert.Equal(t, map[string]any{"requests": 2.6}, got["java.http_requests"])
	assert.Equal(t, map[string]any{"5xx": .6}, got["java.http_server_errors"])
	assert.Equal(t, map[string]any{"4xx": 2.}, got["java.http_client_errors"])
	assert.Equal(t, map[string]any{"in progress": 7.}, got["java.http_active_requests"])
	assert.InDelta(t, (5*.0205+20*.001+12)/26*1000, got["java.http_latency"]["average"], 1e-9)
	duration := got["java.http_request_duration"]
	assert.Equal(t, .5, duration["0.025"])
	assert.Equal(t, 2., duration["0.005"])
	assert.Equal(t, .1, duration["+Inf"])
	assertOpenPool(t, got)
}

func TestLateExportWithoutStatusCode(t *testing.T) {
	const context = "java.http_unclassified_responses"
	ct := newChartTest(t)
	ct.send(testInstance)
	ct.send(testInstance)
	for range 3 {
		ct.tick()
	}
	ct.noStatus()
	got := ct.send(testInstance)
	assert.Equal(t, map[string]any{"requests": .5}, got["java.http_requests"])
	assert.Equal(t, map[string]any{"unclassified": .5}, ct.send(testInstance)[context])
}

// A JVM can end in the second in which its last responses wait for their late chart. The
// next JVM of the service can have started by then.
func TestLastResponsesWithoutStatusCode(t *testing.T) {
	const context, next = "java.http_unclassified_responses", "8388609:12345"
	ct := newChartTest(t)
	ct.send(testInstance)
	ct.noStatus()
	assertGap(t, ct.send(testInstance)[context])

	ct.end(testInstance)
	ct.export = readExport(t)
	ct.ingress.Admit(next, testApplication)
	got := ct.send(next)
	assert.Equal(t, map[string]any{"unclassified": 2.}, got[context])
	assertGap(t, got["java.http_requests"], "the chart continues that of the last JVM")
	assert.NotContains(t, ct.send(next), context)
}

func TestPoolCharts(t *testing.T) {
	const context = "java.pool_connections"
	ct := newChartTest(t)
	resource := ct.export.ResourceMetrics[0]
	all := resource.ScopeMetrics
	ct.send(testInstance)
	assertOpenPool(t, ct.send(testInstance))

	// With valid HTTP-only exports the last closed pool must retire, even when the
	// application continues serving requests.
	resource.ScopeMetrics = all[:1]
	for range 4 {
		assertGap(t, ct.send(testInstance)[context])
	}
	for range 10 {
		assert.NotContains(t, ct.send(testInstance), context)
	}
	for _, chart := range ct.charts {
		assert.NotEqual(t, context, chart.Meta.Context)
	}

	// It opens again, or another pool gets its name.
	resource.ScopeMetrics = all
	assertGap(t, ct.send(testInstance)[context])
	assertOpenPool(t, ct.send(testInstance))
}

// The Servlet instrumentation of the agent can miss a part of each request.
func TestApplicationWithoutDurations(t *testing.T) {
	ct := newChartTest(t)
	ct.scopes()[0].Scope.Name = "io.opentelemetry.servlet-5.0"
	ct.send(testInstance)
	ct.failed()
	got := ct.send(testInstance)
	assert.Contains(t, got, "java.http_requests")
	assert.NotContains(t, got, "java.http_latency")
	assert.NotContains(t, got, "java.http_request_duration")
}

func TestLatency(t *testing.T) {
	bounds := ingest.DurationBounds()
	for name, test := range map[string]struct {
		// requests has their number by range.
		requests     map[int]float64
		sum          float64
		average, p95 float64
	}{
		"no request": {
			average: math.NaN(),
			p95:     math.NaN(),
		},
		"one request": {
			requests: map[int]float64{2: 1}, sum: .012,
			average: .012, p95: .012,
		},
		"two requests in one range": {
			requests: map[int]float64{10: 2}, sum: 2.6,
			average: 1.3, p95: 1 + 1.5*.95,
		},
		"one of two requests is slow": {
			requests: map[int]float64{0: 1, 10: 1}, sum: 1.101,
			average: .5505, p95: 1.101,
		},
		"one request at the end of its range": {
			requests: map[int]float64{2: 1}, sum: .0249,
			average: .0249, p95: .0249,
		},
		"in the first range": {
			requests: map[int]float64{0: 100}, sum: .1,
			average: .001, p95: .00475,
		},
		"few slow requests": {
			requests: map[int]float64{0: 96, 9: 4}, sum: 4,
			average: .04, p95: .005 * 95 / 96,
		},
		"more slow requests": {
			requests: map[int]float64{0: 90, 9: 10}, sum: 10,
			average: .1, p95: .75 + .25*.5,
		},
		"above the last bound": {
			requests: map[int]float64{0: 10, 14: 90}, sum: 2700,
			average: 27, p95: 27,
		},
		"few requests above the last bound": {
			requests: map[int]float64{0: 90, 14: 10}, sum: 120,
			average: 1.2, p95: 10,
		},
		"5 % above the last bound": {
			requests: map[int]float64{0: 95, 14: 5}, sum: 5000,
			average: 50, p95: .005,
		},
		"one request above the last bound": {
			requests: map[int]float64{14: 1}, sum: 30,
			average: 30, p95: 30,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := &metrix.HistogramPoint{Sum: test.sum}
			for i, bound := range bounds {
				h.Count += test.requests[i]
				h.Buckets = append(h.Buckets, metrix.BucketPoint{
					UpperBound:      bound,
					CumulativeCount: h.Count,
				})
			}
			h.Count += test.requests[len(bounds)]
			average, p95 := latency(h)
			assert.InDelta(t, test.average, average, 1e-12)
			assert.InDelta(t, test.p95, p95, 1e-12)
		})
	}
}

func TestJVMChart(t *testing.T) {
	c := New(nil)
	managed, ok := metrix.AsCycleManagedStore(c.store)
	require.True(t, ok)
	cycle := managed.CycleController()
	engine := collecttest.NewChartEngine(t, c)
	app := jvm.Application{
		Name:    testApplication,
		Account: "shop",
	}
	// A nil value is a gap.
	tick := func(jvms *host.JVMs) map[string]any {
		t.Helper()
		cycle.BeginCycle()
		c.metrics.writeJVMs(app, jvms)
		require.NoError(t, cycle.CommitCycleSuccess())
		plan, err := engine.PreparePlan(c.store.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		defer func() { require.NoError(t, plan.Commit()) }()
		values := make(map[string]any)
		for _, action := range plan.Plan().Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				assert.Equal(t, map[string]string{"application": testApplication, "account": "shop"}, a.Labels)
			case chartengine.UpdateChartAction:
				for _, v := range a.Values {
					values[v.Name] = v.Int64
					if v.IsEmpty {
						values[v.Name] = nil
					}
				}
			}
		}
		return values
	}
	counts := map[string]any{
		"collecting": int64(1),
		"no data":    int64(2),
		"waiting":    int64(3),
		"refused":    int64(4),
		"not loaded": int64(5),
	}
	assert.Equal(t, counts, tick(&host.JVMs{
		Collecting: 1,
		NoData:     2,
		Waiting:    3,
		Refused:    4,
		NotLoaded:  5,
	}))
	for state := range counts {
		counts[state] = nil
	}
	assert.Equal(t, counts, tick(nil), "unknown JVMs are a gap")
	for state := range counts {
		counts[state] = int64(0)
	}
	assert.Equal(t, counts, tick(&host.JVMs{}), "no JVM is a measured zero")
}

func TestIndependentProducerCharts(t *testing.T) {
	c := New(nil)
	ingress := ingest.New()
	export := readExport(t)
	now := time.Unix(1791540100, 0)
	collect := func(at time.Time) []host.Export {
		var exports []host.Export
		for _, app := range ingress.Collect(at, host.SourceMaxAge) {
			exports = append(exports, host.Export{
				Application: app,
				JVM:         app.Instance,
				Account:     "shop",
			})
		}
		return exports
	}
	payloads := make(map[string]*collectorv1.ExportMetricsServiceRequest)
	for _, instance := range []string{"broken", "healthy"} {
		ingress.Admit(instance, testApplication)
		payloads[instance] = proto.CloneOf(export)
		resource := payloads[instance].ResourceMetrics[0]
		resource.ScopeMetrics = resource.ScopeMetrics[:1]
	}
	payloads["broken"].ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram().DataPoints[0].ExplicitBounds[0] = 0.001
	managed, ok := metrix.AsCycleManagedStore(c.store)
	require.True(t, ok)
	cycle := managed.CycleController()
	for range 2 {
		for instance, payload := range payloads {
			fakehost.StampExport(payload, now)
			_, err := ingress.Ingest(instance, payload, now)
			assert.Equal(t, instance == "broken", err != nil)
		}
		cycle.BeginCycle()
		exports := collect(now)
		require.Len(t, exports, 1)
		assert.Equal(t, "healthy", exports[0].Instance)
		c.metrics.writeCycle(exports)
		require.NoError(t, cycle.CommitCycleSuccess())
		now = now.Add(time.Second)
	}
	requests, ok := c.store.Read(metrix.ReadFlatten()).Value("http_requests", metrix.Labels{
		"measure_field": "requests",
		"jvm":           "healthy",
		"account":       "shop",
		"application":   testApplication,
	})
	assert.True(t, ok)
	assert.Zero(t, requests)
}
