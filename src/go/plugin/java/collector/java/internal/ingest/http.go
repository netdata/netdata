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
	tomcat        = "io.opentelemetry.tomcat-10.0"
	servlet       = "io.opentelemetry.servlet-5.0"
	serverVersion = "2.34.0-alpha"
	serverSchema  = "https://opentelemetry.io/schemas/1.41.0"
)

// Fixed by HttpViews. No source can select the metrix descriptor for peers.
var bounds = [...]float64{.005, .01, .025, .05, .075, .1, .25, .5, .75, 1, 2.5, 5, 7.5, 10}

// DurationBounds returns the finite upper bounds of the server duration histogram in seconds.
func DurationBounds() []float64 { return slices.Clone(bounds[:]) }

type stream struct {
	servlet bool
	status  int64 // 0 is absent
}

type cumulative struct {
	start, count uint64
	sum          float64
	buckets      [len(bounds) + 1]uint64
}

type httpTotals struct {
	Requests, Errors, Unclassified uint64
}

func (t *httpTotals) add(status int64, n uint64) {
	t.Requests += n
	switch {
	case status == 0:
		t.Unclassified += n
	case status >= 500:
		t.Errors += n
	}
}

// Interval describes one comparable pair of nominal one-second exports.
type Interval struct {
	httpTotals
	Duration *metrix.HistogramPoint
	stamp    uint64
}

type httpExport struct {
	points        map[stream]cumulative
	stamp         uint64
	total         httpTotals
	sum           float64
	first         uint64
	rows, unknown int
	invalid       bool
}

type httpState struct {
	last   httpExport
	reason string
}

func (e *httpExport) add(scope *metricsv1.ScopeMetrics, m *metricsv1.Metric, now time.Time) {
	source := scope.GetScope()
	n := max(1, pointCount(m))
	if source.GetName() != tomcat && source.GetName() != servlet {
		e.unknown += n
		return
	}
	e.rows += n
	h := m.GetHistogram()
	if source.Version != serverVersion || scope.SchemaUrl != serverSchema || len(source.Attributes) != 0 ||
		source.DroppedAttributesCount != 0 || m.Unit != "s" || len(h.GetDataPoints()) == 0 ||
		h.AggregationTemporality != metricsv1.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE {
		e.invalid = true
		return
	}
	if e.points == nil {
		e.points = make(map[stream]cumulative)
	}
	for _, p := range h.DataPoints {
		status, ok := responseStatus(p.GetAttributes())
		k := stream{servlet: source.Name == servlet, status: status}
		_, duplicate := e.points[k]
		if !ok || duplicate || !current(p.GetTimeUnixNano(), now, gap) ||
			e.stamp != 0 && p.TimeUnixNano != e.stamp || !validHistogram(p) {
			e.invalid = true
			return
		}
		// Keep counts exact up to the point where chart values become float64.
		if p.Count > (1<<53)-e.total.Requests || math.IsInf(e.sum+p.GetSum(), 0) {
			e.invalid = true
			return
		}
		if e.first == 0 || p.StartTimeUnixNano < e.first {
			e.first = p.StartTimeUnixNano
		}
		c := cumulative{start: p.StartTimeUnixNano, count: p.Count, sum: p.GetSum()}
		copy(c.buckets[:], p.BucketCounts)
		e.points[k] = c
		e.total.add(status, c.count)
		e.sum += c.sum
		e.stamp = p.TimeUnixNano
	}
}

func responseStatus(attrs []*commonv1.KeyValue) (int64, bool) {
	if len(attrs) == 0 {
		return 0, true
	}
	if len(attrs) != 1 || attrs[0].GetKey() != "http.response.status_code" {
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

func (s *httpState) update(e httpExport, result *Result) *Interval {
	result.Rejected += e.unknown
	if e.rows == 0 {
		if e.unknown != 0 {
			s.reason = "Unverified HTTP source"
		}
		return nil
	}
	if e.invalid || e.stamp <= s.last.stamp {
		result.Rejected += e.rows
		s.reason = "Invalid, late or duplicate HTTP export"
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
	if e.unknown != 0 {
		reason += " (unverified source excluded)"
	}
	s.reason = reason
	return next
}

func (e httpExport) compare(old httpExport) (*Interval, string, bool) {
	if old.stamp == 0 {
		return nil, "Baseline only", true
	}
	for k := range old.points {
		if _, ok := e.points[k]; !ok {
			return nil, "Missing HTTP stream", false
		}
	}
	var delta cumulative
	var totals httpTotals
	var partial, reset bool
	for k, p := range e.points {
		prev, exists := old.points[k]
		if exists && p.start != prev.start {
			if p.start <= old.stamp {
				return nil, "Overlapping HTTP epochs", false
			}
			reset = true
			continue
		}
		// A newly appearing status can be counted from zero only when its
		// handle was created since the previous complete export.
		if !exists && p.start < old.stamp {
			reset = true
			continue
		}
		if p.count < prev.count || p.sum < prev.sum || p.count == prev.count && p.sum != prev.sum {
			return nil, "Regressing HTTP counter", false
		}
		for i, count := range p.buckets {
			if count < prev.buckets[i] {
				return nil, "Regressing HTTP bucket", false
			}
			delta.buckets[i] += count - prev.buckets[i]
		}
		delta.sum += p.sum - prev.sum
		totals.add(k.status, p.count-prev.count)
		partial = partial || k.servlet && p.count > prev.count
	}
	if reset {
		return nil, "Changed HTTP history, baseline only", true
	}
	if math.IsInf(delta.sum, 0) {
		return nil, "Invalid HTTP duration sum", false
	}
	elapsed := time.Duration(e.stamp - old.stamp)
	if elapsed >= gap || elapsed < time.Second/2 {
		return nil, "Irregular HTTP interval, baseline only", true
	}
	interval := &Interval{httpTotals: totals, stamp: e.stamp}
	reason := "Collecting"
	if totals.Unclassified != 0 {
		reason += " (incomplete status)"
	}
	if partial {
		// A Servlet observation may have missed time before live attach.
		return interval, reason + " (partial duration omitted)", true
	}
	h := &metrix.HistogramPoint{Count: float64(totals.Requests), Sum: delta.sum, Buckets: make([]metrix.BucketPoint, len(bounds))}
	var cumulativeCount uint64
	for i, b := range bounds {
		cumulativeCount += delta.buckets[i]
		h.Buckets[i] = metrix.BucketPoint{UpperBound: b, CumulativeCount: float64(cumulativeCount)}
	}
	interval.Duration = h
	return interval, reason, true
}

func (s *httpState) status(now time.Time, maxAge time.Duration) string {
	status := s.reason
	if s.last.stamp == 0 {
		if status == "" {
			return "Not observed"
		}
		return status
	}
	if !current(s.last.stamp, now, maxAge) {
		status = "Stale HTTP data"
	}
	t := s.last.total
	return fmt.Sprintf("%s · %d requests, %d 5xx, %d unclassified since %s", status,
		t.Requests, t.Errors, t.Unclassified, time.Unix(0, int64(s.last.first)).UTC().Format(time.RFC3339Nano))
}
