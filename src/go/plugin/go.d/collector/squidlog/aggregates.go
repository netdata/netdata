// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"math"
	"strings"
	"unicode"

	"github.com/axiomhq/hyperloglog"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// aggregate collects the values of log lines in memory. A poll can read thousands of lines, so the metric store gets one
// value per series after the last line. Every poll writes all aggregates, because the store drops idle series.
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

func (t *total) add(n float64) { t.value += n }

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
	if s.count == 0 {
		s.min, s.max = value, value
	}
	s.min, s.max = min(s.min, value), max(s.max, value)
	s.sum += value
	s.count++
}

func (s *pollSummary) write() {
	s.gauges.ObserveFields(map[string]float64{
		"min": s.min,
		"max": s.max,
		"avg": math.Trunc(s.sum / max(s.count, 1)),
	})
	s.count, s.sum, s.min, s.max = 0, 0, 0, 0
}
