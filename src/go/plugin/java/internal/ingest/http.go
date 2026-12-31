// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
)

const (
	metricHTTPSummary = "netdata.http.summary"

	tomcatScope  = "io.opentelemetry.tomcat-10.0"
	servletScope = "io.opentelemetry.servlet-5.0"

	statusCodeAttribute = "http.response.status_code"

	// maxExactCount keeps counts exact when chart values become float64.
	maxExactCount = 1 << 53
)

// instrumentation is a version of the agent as its HTTP metrics tell it.
type instrumentation struct {
	version string
	schema  string
}

// supportedInstrumentation has every version that Netdata has shipped, because a JVM
// keeps its agent until it restarts, across updates of Netdata.
var supportedInstrumentation = map[instrumentation]struct{}{
	{version: "2.34.0-alpha", schema: "https://opentelemetry.io/schemas/1.41.0"}: {},
}

// Fixed by HttpViews. No source can select the metrix descriptor for peers.
var bounds = [...]float64{.005, .01, .025, .05, .075, .1, .25, .5, .75, 1, 2.5, 5, 7.5, 10}

// DurationBounds returns the finite upper bounds of the server duration histogram in seconds.
func DurationBounds() []float64 { return slices.Clone(bounds[:]) }

const (
	// reasonStarting stands for the first data of a series, which has nothing to compare with.
	reasonStarting     = "Starting"
	reasonInconsistent = "Skipped inconsistent data"
	reasonInvalid      = "Skipped invalid data"
	reasonLate         = "Skipped late data"
)

// stream identifies one source histogram.
type stream struct {
	servlet bool
	status  int64 // 0 is absent
}

// cumulative is a histogram counted since start.
type cumulative struct {
	start   uint64
	count   uint64
	sum     float64
	buckets [len(bounds) + 1]uint64
}

type httpTotals struct {
	Requests uint64
	// ClientErrors has the responses with status 4xx.
	ClientErrors uint64
	// ServerErrors has the responses with status 5xx.
	ServerErrors uint64
	Unclassified uint64
}

func (t *httpTotals) add(status int64, n uint64) {
	t.Requests += n
	switch {
	case status == 0:
		t.Unclassified += n
	case status >= 500:
		t.ServerErrors += n
	case status >= 400:
		t.ClientErrors += n
	}
}

// Interval has what was counted between two exports.
type Interval struct {
	httpTotals
	// Duration is nil when it cannot cover every counted request.
	Duration *metrix.HistogramPoint
	// Seconds is the number of seconds that the counts and durations belong to.
	Seconds float64
}

// httpExport is the HTTP part of one export.
type httpExport struct {
	points map[stream]cumulative
	// stamp is the time shared by all points.
	stamp       uint64
	oldestStart uint64
	total       httpTotals
	sum         float64
	rows        int
	// unverifiedRows come from instrumentation other than Tomcat and Servlet.
	unverifiedRows int
	invalid        bool
	late           bool
}

type httpState struct {
	last httpExport
	// reason is a text for users.
	reason string
}

func (e *httpExport) add(scope *metricsv1.ScopeMetrics, m *metricsv1.Metric, now time.Time) {
	source := scope.GetScope().GetName()
	rows := max(1, pointCount(m))
	if source != tomcatScope && source != servletScope {
		e.unverifiedRows += rows
		return
	}
	e.rows += rows
	if !validSummary(scope, m) {
		e.invalid = true
		return
	}
	for _, p := range m.GetHistogram().GetDataPoints() {
		if delayed(p.GetTimeUnixNano(), now) {
			e.late = true
			return
		}
		if !e.record(p, source == servletScope, now) {
			e.invalid = true
			return
		}
	}
}

// validHTTPSource reports whether Netdata knows how this instrumentation counts requests.
func validHTTPSource(scope *metricsv1.ScopeMetrics) bool {
	source := scope.GetScope()
	_, supported := supportedInstrumentation[instrumentation{
		version: source.GetVersion(),
		schema:  scope.GetSchemaUrl(),
	}]
	return supported && (source.GetName() == tomcatScope || source.GetName() == servletScope) &&
		len(source.GetAttributes()) == 0 && source.GetDroppedAttributesCount() == 0
}

func validSummary(scope *metricsv1.ScopeMetrics, m *metricsv1.Metric) bool {
	h := m.GetHistogram()
	return validHTTPSource(scope) && m.GetUnit() == "s" && len(h.GetDataPoints()) != 0 &&
		h.GetAggregationTemporality() == metricsv1.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE
}

func (e *httpExport) record(p *metricsv1.HistogramDataPoint, servlet bool, now time.Time) bool {
	status, ok := responseStatus(p.GetAttributes())
	if !ok || !current(p.GetTimeUnixNano(), now, maxDelay) || !validHistogram(p) {
		return false
	}
	k := stream{
		servlet: servlet,
		status:  status,
	}
	if _, duplicate := e.points[k]; duplicate || e.stamp != 0 && p.TimeUnixNano != e.stamp {
		return false
	}
	if p.Count > maxExactCount-e.total.Requests || math.IsInf(e.sum+p.GetSum(), 0) {
		return false
	}
	c := cumulative{
		start: p.StartTimeUnixNano,
		count: p.Count,
		sum:   p.GetSum(),
	}
	copy(c.buckets[:], p.BucketCounts)
	if e.points == nil {
		e.points = make(map[stream]cumulative)
	}
	e.points[k] = c
	e.stamp = p.TimeUnixNano
	if e.oldestStart == 0 || c.start < e.oldestStart {
		e.oldestStart = c.start
	}
	e.total.add(status, c.count)
	e.sum += c.sum
	return true
}

// hasDurations reports whether a stream measures requests from their start. The Servlet
// instrumentation can miss a part of them.
func (e httpExport) hasDurations() bool {
	for k := range e.points {
		if !k.servlet {
			return true
		}
	}
	return false
}

// responseStatus returns 0 for a response without a status code.
func responseStatus(attrs []*commonv1.KeyValue) (int64, bool) {
	if len(attrs) == 0 {
		return 0, true
	}
	if len(attrs) != 1 || attrs[0].GetKey() != statusCodeAttribute {
		return 0, false
	}
	v, ok := attrs[0].GetValue().GetValue().(*commonv1.AnyValue_IntValue)
	if !ok || v.IntValue < 100 || v.IntValue > 599 {
		return 0, false
	}
	return v.IntValue, true
}

func validHistogram(p *metricsv1.HistogramDataPoint) bool {
	if p.Flags != 0 || p.StartTimeUnixNano == 0 || p.StartTimeUnixNano >= p.TimeUnixNano ||
		p.Sum == nil || *p.Sum < 0 || math.IsNaN(*p.Sum) || math.IsInf(*p.Sum, 0) ||
		len(p.BucketCounts) != len(bounds)+1 || !slices.Equal(p.ExplicitBounds, bounds[:]) {
		return false
	}
	remaining := p.Count
	for _, count := range p.BucketCounts {
		if count > remaining {
			return false
		}
		remaining -= count
	}
	return remaining == 0 && (p.Count != 0 || p.GetSum() == 0)
}

func (s *httpState) update(e httpExport, result *Result) *httpGrowth {
	result.Rejected += e.unverifiedRows
	if e.rows == 0 {
		if e.unverifiedRows != 0 {
			s.reason = "The HTTP server is not supported"
		}
		return nil
	}
	if e.invalid {
		result.Rejected += e.rows
		s.reason = reasonInvalid
		return nil
	}
	if e.late || e.stamp <= s.last.stamp {
		// Its requests are part of the next export, because the baseline stays.
		result.Rejected += e.rows
		s.reason = reasonLate
		return nil
	}
	next, reason, ok := e.compare(s.last)
	if !ok {
		result.Rejected += e.rows
		s.reason = reason
		return nil
	}
	result.Accepted += e.rows
	s.last = e
	if e.unverifiedRows != 0 {
		reason += ", other HTTP servers are not counted"
	}
	s.reason = reason
	return next
}

// compare returns what the export added to the previous one. Without growth,
// ok distinguishes a new baseline from an export to reject.
func (e httpExport) compare(old httpExport) (growth *httpGrowth, reason string, ok bool) {
	if old.stamp == 0 {
		return nil, reasonStarting, true
	}
	for k := range old.points {
		if _, ok := e.points[k]; !ok {
			return nil, reasonInconsistent, false
		}
	}
	growth = &httpGrowth{
		from: old.stamp,
		to:   e.stamp,
	}
	reset := false
	for k, p := range e.points {
		prev, exists := old.points[k]
		restarted := exists && p.start != prev.start
		if restarted && p.start <= old.stamp {
			return nil, reasonInconsistent, false
		}
		// A newly appearing status can be counted from zero only when its
		// handle was created since the previous complete export.
		if restarted || !exists && p.start < old.stamp {
			reset = true
			continue
		}
		if reason := growth.add(k, p, prev); reason != "" {
			return nil, reason, false
		}
	}
	if reset {
		return nil, reasonStarting, true
	}
	if math.IsInf(growth.sum, 0) {
		return nil, reasonInconsistent, false
	}
	if growth.distance() >= maxDistance {
		return nil, "Skipped a long time without data", true
	}
	reason = "Collecting"
	if growth.servlet {
		reason += ", without response times"
	}
	return growth, reason, true
}

// httpGrowth accumulates what every stream added between two exports.
type httpGrowth struct {
	// from and to are the times of the exports.
	from, to uint64

	totals  httpTotals
	sum     float64
	buckets [len(bounds) + 1]uint64
	// servlet is set when requests observed by the Servlet instrumentation contribute.
	servlet bool
	// measured is set when a stream with complete durations exists.
	measured bool
}

// add returns a reason when the stream went backwards.
func (g *httpGrowth) add(k stream, p, prev cumulative) (reason string) {
	if p.count < prev.count || p.sum < prev.sum || p.count == prev.count && p.sum != prev.sum {
		return reasonInconsistent
	}
	for i, count := range p.buckets {
		if count < prev.buckets[i] {
			return reasonInconsistent
		}
		g.buckets[i] += count - prev.buckets[i]
	}
	g.sum += p.sum - prev.sum
	g.totals.add(k.status, p.count-prev.count)
	g.servlet = g.servlet || k.servlet && p.count > prev.count
	g.measured = g.measured || !k.servlet
	return ""
}

func (g *httpGrowth) distance() time.Duration { return time.Duration(g.to - g.from) }

// join returns both parts as one. Without a common export, something between them is
// unknown, and only the later part remains.
func (g *httpGrowth) join(next *httpGrowth) *httpGrowth {
	if next == nil {
		return g
	}
	if g == nil || g.to != next.from || g.distance()+next.distance() >= maxDistance {
		return next
	}
	joined := *next
	joined.from = g.from
	joined.totals.Requests += g.totals.Requests
	joined.totals.ClientErrors += g.totals.ClientErrors
	joined.totals.ServerErrors += g.totals.ServerErrors
	joined.totals.Unclassified += g.totals.Unclassified
	joined.sum += g.sum
	for i, count := range g.buckets {
		joined.buckets[i] += count
	}
	joined.servlet = joined.servlet || g.servlet
	return &joined
}

// interval spreads the growth over a number of seconds.
func (g *httpGrowth) interval(seconds float64) *Interval {
	interval := &Interval{
		httpTotals: g.totals,
		Seconds:    seconds,
	}
	// A Servlet observation may have missed time before live attach.
	if g.measured && !g.servlet {
		interval.Duration = g.histogram()
	}
	return interval
}

func (g *httpGrowth) histogram() *metrix.HistogramPoint {
	h := &metrix.HistogramPoint{
		Count:   float64(g.totals.Requests),
		Sum:     g.sum,
		Buckets: make([]metrix.BucketPoint, len(bounds)),
	}
	var count uint64
	for i, bound := range bounds {
		count += g.buckets[i]
		h.Buckets[i] = metrix.BucketPoint{
			UpperBound:      bound,
			CumulativeCount: float64(count),
		}
	}
	return h
}

func (s *httpState) status(now time.Time, maxAge time.Duration) string {
	status := s.reason
	if s.last.stamp == 0 {
		if status == "" {
			return "No requests yet"
		}
		return status
	}
	if !current(s.last.stamp, now, maxAge) {
		status = "No current data"
	}
	t := s.last.total
	unclassified := ""
	if t.Unclassified != 0 {
		unclassified = fmt.Sprintf(", %d without a status code,", t.Unclassified)
	}
	return fmt.Sprintf("%s · %d requests, %d server errors%s since %s", status,
		t.Requests, t.ServerErrors, unclassified, time.Unix(0, int64(s.last.oldestStart)).UTC().Format("2006-01-02 15:04 UTC"))
}
