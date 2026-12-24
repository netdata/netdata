// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/axiomhq/hyperloglog"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// aggregate collects the values of log lines in memory. A poll can read thousands of lines, so the metric store gets one
// value per series after the last line. Every poll writes all aggregates, because the store drops idle series.
//
// A total, totalsByLabel or durationHistogram is nil when the log does not have its field. Adding to it does nothing.
type aggregate interface {
	write()
}

// aggregateSet creates the aggregates of a job and writes them.
type aggregateSet struct {
	meter      metrix.SnapshotMeter
	aggregates []aggregate
}

func (s *aggregateSet) write() {
	for _, a := range s.aggregates {
		a.write()
	}
}

// total counts for the lifetime of the job.
type total struct {
	value   float64
	counter metrix.SnapshotCounter
}

func (s *aggregateSet) newTotal(name string) *total {
	t := &total{
		counter: s.meter.Counter(name),
	}
	s.aggregates = append(s.aggregates, t)
	return t
}

func (t *total) add(n float64) {
	if t != nil {
		t.value += n
	}
}

func (t *total) write() { t.counter.ObserveTotal(t.value) }

// totalsByLabel has one total for every value of a label.
type totalsByLabel struct {
	totals  map[string]*total
	counter metrix.SnapshotCounterVec
}

func (s *aggregateSet) newTotalsByLabel(name, label string, values ...string) *totalsByLabel {
	t := &totalsByLabel{
		totals:  make(map[string]*total),
		counter: s.meter.Vec(label).Counter(name),
	}
	for _, value := range values {
		t.addValue(value)
	}
	s.aggregates = append(s.aggregates, t)
	return t
}

// inc returns false when value cannot name a dimension because it has a space.
func (t *totalsByLabel) inc(value string) bool {
	if t == nil {
		return true
	}
	total, ok := t.totals[value]
	if !ok {
		if strings.ContainsFunc(value, unicode.IsSpace) {
			return false
		}
		total = t.addValue(value)
	}
	total.add(1)
	return true
}

func (t *totalsByLabel) addValue(value string) *total {
	// The value is a part of the log line. Without a copy it keeps the whole line in memory.
	value = strings.Clone(value)
	v := &total{
		counter: t.counter.WithLabelValues(value),
	}
	t.totals[value] = v
	return v
}

func (t *totalsByLabel) write() {
	for _, total := range t.totals {
		total.write()
	}
}

// uniqueCount estimates the number of different values in one poll.
type uniqueCount struct {
	sketch *hyperloglog.Sketch
	gauge  metrix.SnapshotGauge
}

func (s *aggregateSet) newUniqueCount(name string) *uniqueCount {
	u := &uniqueCount{
		sketch: hyperloglog.New(),
		gauge:  s.meter.Gauge(name),
	}
	s.aggregates = append(s.aggregates, u)
	return u
}

func (u *uniqueCount) add(value string) { u.sketch.Insert([]byte(value)) }

func (u *uniqueCount) write() {
	u.gauge.Observe(float64(u.sketch.Estimate()))
	u.sketch = hyperloglog.New()
}

// pollSummary has the minimum, maximum and average of the values in one poll. They are 0 in a poll without values.
type pollSummary struct {
	count, sum, min, max float64
	gauges               metrix.SnapshotMeasureSetGauge
}

func (s *aggregateSet) newPollSummary(name string) *pollSummary {
	p := &pollSummary{
		gauges: s.meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "min",
			},
			metrix.MeasureFieldSpec{
				Name: "max",
			},
			metrix.MeasureFieldSpec{
				Name: "avg",
			},
		)),
	}
	s.aggregates = append(s.aggregates, p)
	return p
}

func (s *pollSummary) add(value float64) {
	sum := s.sum + value
	if !isFinite(sum) {
		return
	}
	if s.count == 0 {
		s.min, s.max = value, value
	}
	s.min, s.max = min(s.min, value), max(s.max, value)
	s.sum = sum
	s.count++
}

func (s *pollSummary) write() {
	s.gauges.ObserveFields(map[string]float64{
		"min": math.Trunc(s.min),
		"max": math.Trunc(s.max),
		"avg": math.Trunc(s.sum / max(s.count, 1)),
	})
	s.count, s.sum, s.min, s.max = 0, 0, 0, 0
}

// durationHistogram counts durations by range, in seconds, for the lifetime of the job.
type durationHistogram struct {
	point     metrix.HistogramPoint
	histogram metrix.SnapshotHistogram
}

// newDurationHistogram returns nil when there are no bounds: the histogram is off.
func (s *aggregateSet) newDurationHistogram(name string, bounds []float64) *durationHistogram {
	if len(bounds) == 0 {
		return nil
	}
	bounds = slices.Compact(slices.Sorted(slices.Values(bounds)))
	h := &durationHistogram{
		histogram: s.meter.Histogram(name, metrix.WithHistogramBounds(bounds...)),
	}
	for _, bound := range bounds {
		h.point.Buckets = append(h.point.Buckets, metrix.BucketPoint{
			UpperBound: bound,
		})
	}
	s.aggregates = append(s.aggregates, h)
	return h
}

func (h *durationHistogram) add(seconds float64) {
	if h == nil || !isFinite(h.point.Sum+seconds) {
		return
	}
	for i := range h.point.Buckets {
		if bucket := &h.point.Buckets[i]; seconds <= bucket.UpperBound {
			bucket.CumulativeCount++
		}
	}
	h.point.Count++
	h.point.Sum += seconds
}

func (h *durationHistogram) write() { h.histogram.ObservePoint(h.point) }

// isFinite guards the metric store, which panics on infinity and NaN. A log line can have both.
func isFinite(v float64) bool { return !math.IsInf(v, 0) && !math.IsNaN(v) }
