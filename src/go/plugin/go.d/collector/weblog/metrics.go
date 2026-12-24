// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/axiomhq/hyperloglog"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Aggregate locally while reading the log. Publish once per series, including
// unchanged totals on idle polls so incremental charts report zero traffic.
type metrics struct {
	requests, unmatched    float64
	total, excluded        metrix.SnapshotCounter
	vhosts, ports, schemes counts
	methods, versions      counts
	sslProtocols, ciphers  counts
	matches                counts
	clients                *clients
	responses              *responses
	traffic                traffic
	upstream               *summary
	urls                   map[string]*urlStats
	fields                 map[string]counts
	times, numbers         map[string]*summary
}

type clients struct {
	ipv4, ipv6       float64
	unique4, unique6 *hyperloglog.Sketch
	requests         metrix.SnapshotMeasureSetCounter
	unique           metrix.SnapshotMeasureSetGauge
}

type responses struct {
	types   counts
	grouped bool
	codes   [5]counts
	classes [5]float64
	byClass metrix.SnapshotMeasureSetCounter
}

type urlStats struct {
	codes, methods counts
	traffic        traffic
}

type traffic struct {
	sent, received float64
	bytes          metrix.SnapshotMeasureSetCounter
	duration       *summary
}

// Dimensions live for the job. Bind their handles on first sight so that
// subsequent lines only update a total, without retaining whole CSV records.
type counts struct {
	totals  map[string]*dimensionTotal
	counter metrix.SnapshotCounterVec
}

type dimensionTotal struct {
	value  float64
	metric metrix.SnapshotCounter
}

func newCounts(meter metrix.SnapshotMeter, name, label string, initial ...string) counts {
	c := counts{
		totals:  make(map[string]*dimensionTotal),
		counter: meter.Vec(label).Counter(name),
	}
	for _, value := range initial {
		c.bind(value)
	}
	return c
}

func (c counts) bind(key string) *dimensionTotal {
	key = strings.Clone(key)
	d := &dimensionTotal{
		metric: c.counter.WithLabelValues(key),
	}
	c.totals[key] = d
	return d
}

func (c counts) add(key string) {
	if c.totals == nil {
		return
	}
	d := c.totals[key]
	if d == nil {
		d = c.bind(key)
	}
	d.value++
}

func (c counts) publish() {
	for _, d := range c.totals {
		d.metric.ObserveTotal(d.value)
	}
}

func fields(names ...string) metrix.InstrumentOption {
	specs := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		specs[i].Name = name
	}
	return metrix.WithMeasureSetFields(specs...)
}

func (c *Collector) newMetrics(line *logLine) *metrics {
	meter := c.store.Write().SnapshotMeter("")
	m := &metrics{
		total:    meter.Counter("requests"),
		excluded: meter.Counter("req_unmatched"),
		// SSL can appear for the first time after detection.
		sslProtocols: newCounts(meter, "req_ssl_proto", "protocol"),
		ciphers:      newCounts(meter, "req_ssl_cipher_suite", "cipher"),
		urls:         make(map[string]*urlStats),
		fields:       make(map[string]counts),
		times:        make(map[string]*summary),
		numbers:      make(map[string]*summary),
	}
	if line.hasVhost() {
		m.vhosts = newCounts(meter, "req_vhost", "vhost")
	}
	if line.hasPort() {
		m.ports = newCounts(meter, "req_port", "port")
	}
	if line.hasReqScheme() {
		m.schemes = newCounts(meter, "req_scheme", "scheme", "http", "https")
	}
	if line.hasReqMethod() {
		m.methods = newCounts(meter, "req_method", "method")
	}
	if line.hasReqProto() {
		m.versions = newCounts(meter, "req_version", "version")
	}
	if line.hasReqClient() {
		ip := fields("ipv4", "ipv6")
		m.clients = &clients{
			requests: meter.MeasureSetCounter("req", ip),
			unique:   meter.MeasureSetGauge("uniq", ip),
		}
	}
	if line.hasRespCode() {
		r := &responses{
			types:   newCounts(meter, "req_type", "type", "success", "bad", "redirect", "error"),
			grouped: c.GroupRespCodes,
			byClass: meter.MeasureSetCounter("resp", fields("1xx", "2xx", "3xx", "4xx", "5xx")),
		}
		if r.grouped {
			for i := range r.codes {
				r.codes[i] = newCounts(meter, fmt.Sprintf("resp_code_%dxx", i+1), "code")
			}
		} else {
			r.codes[0] = newCounts(meter, "resp_code", "code")
		}
		m.responses = r
	}
	m.traffic = newTraffic(meter, line, "", c.Histogram)
	if line.hasUpsRespTime() {
		m.upstream = newSummary(meter, "upstream_resp_time", c.Histogram)
	}
	if line.hasReqURL() && len(c.URLPatterns) > 0 {
		m.matches = newCounts(meter, "req_url_ptn", "pattern")
	}
	for i, p := range c.URLPatterns {
		prefix := urlPrefix(i)
		u := &urlStats{
			traffic: newTraffic(meter, line, prefix, nil),
		}
		if line.hasReqMethod() {
			u.methods = newCounts(meter, prefix+"req_method", "method")
		}
		if line.hasReqURL() {
			u.codes = newCounts(meter, prefix+"resp_code", "code")
			m.matches.bind(p.Name)
		}
		m.urls[p.Name] = u
	}
	if line.hasCustomFields() {
		for i, f := range c.CustomFields {
			v := newCounts(meter, fieldMetric(i), "pattern")
			for _, p := range f.Patterns {
				v.bind(p.Name)
			}
			m.fields[f.Name] = v
		}
		for i, f := range c.CustomTimeFields {
			m.times[f.Name] = newSummary(meter, timeMetric(i), f.Histogram)
		}
		for i, f := range c.CustomNumericFields {
			s := newSummary(meter, numericMetric(i), nil)
			s.multiplier = float64(f.Multiplier)
			m.numbers[f.Name] = s
		}
	}
	return m
}

func newTraffic(meter metrix.SnapshotMeter, l *logLine, prefix string, bounds []float64) traffic {
	var t traffic
	if l.hasReqSize() || l.hasRespSize() {
		t.bytes = meter.MeasureSetCounter(prefix+"bytes", fields("received", "sent"))
	}
	if l.hasReqProcTime() {
		t.duration = newSummary(meter, prefix+"req_proc_time", bounds)
	}
	return t
}

func (t *traffic) add(l *logLine) {
	if l.hasReqSize() {
		t.received += float64(l.reqSize)
	}
	if l.hasRespSize() {
		t.sent += float64(l.respSize)
	}
	if l.hasReqProcTime() {
		t.duration.add(l.reqProcTime, l.reqProcTime)
	}
}

func (t *traffic) publish() {
	if t.bytes != nil {
		t.bytes.ObserveTotalFields(map[string]float64{"received": t.received, "sent": t.sent})
	}
	t.duration.publish()
}

func (m *metrics) resetPoll() {
	if c := m.clients; c != nil {
		c.unique4, c.unique6 = hyperloglog.New(), hyperloglog.New()
	}
	m.traffic.duration.reset()
	m.upstream.reset()
	for _, u := range m.urls {
		u.traffic.duration.reset()
	}
	for _, s := range m.times {
		s.reset()
	}
	for _, s := range m.numbers {
		s.reset()
	}
}

func (m *metrics) publish() {
	m.total.ObserveTotal(m.requests)
	m.excluded.ObserveTotal(m.unmatched)
	m.vhosts.publish()
	m.ports.publish()
	m.schemes.publish()
	m.methods.publish()
	m.versions.publish()
	m.sslProtocols.publish()
	m.ciphers.publish()
	m.matches.publish()
	if c := m.clients; c != nil {
		c.requests.ObserveTotalFields(map[string]float64{"ipv4": c.ipv4, "ipv6": c.ipv6})
		c.unique.ObserveFields(
			map[string]float64{"ipv4": float64(c.unique4.Estimate()), "ipv6": float64(c.unique6.Estimate())},
		)
	}
	if r := m.responses; r != nil {
		r.types.publish()
		r.byClass.ObserveTotalFields(map[string]float64{
			"1xx": r.classes[0], "2xx": r.classes[1], "3xx": r.classes[2], "4xx": r.classes[3], "5xx": r.classes[4],
		})
		for _, v := range r.codes {
			v.publish()
		}
	}
	m.traffic.publish()
	m.upstream.publish()
	for _, u := range m.urls {
		u.codes.publish()
		u.methods.publish()
		u.traffic.publish()
	}
	for _, f := range m.fields {
		f.publish()
	}
	for _, s := range m.times {
		s.publish()
	}
	for _, s := range m.numbers {
		s.publish()
	}
}

// The summary covers one poll. The histogram spans the lifetime of the job.
type summary struct {
	min, max, sum, count float64
	multiplier           float64
	gauge                metrix.SnapshotMeasureSetGauge
	histogram            metrix.SnapshotHistogram
	point                metrix.HistogramPoint
	ranges               []float64
}

func newSummary(meter metrix.SnapshotMeter, name string, bounds []float64) *summary {
	s := &summary{
		gauge: meter.MeasureSetGauge(name, fields("min", "max", "avg")),
	}
	if len(bounds) > 0 {
		bounds = slices.Clone(bounds)
		slices.Sort(bounds)
		bounds = slices.Compact(bounds)
		s.histogram = meter.Histogram(name+"_hist", metrix.WithHistogramBounds(bounds...))
		s.ranges = make([]float64, len(bounds))
		for _, b := range bounds {
			s.point.Buckets = append(s.point.Buckets, metrix.BucketPoint{
				UpperBound: b,
			})
		}
	}
	return s
}

func (s *summary) reset() {
	if s != nil {
		s.min, s.max, s.sum, s.count = 0, 0, 0, 0
	}
}

func (s *summary) add(value, micros float64) {
	if s == nil || math.IsInf(value, 0) || math.IsNaN(value) {
		return
	}
	if math.IsInf(s.sum+value, 0) {
		return
	}
	if s.count == 0 {
		s.min, s.max = value, value
	} else {
		s.min = min(s.min, value)
		s.max = max(s.max, value)
	}
	s.sum += value
	s.count++
	if s.histogram == nil || math.IsInf(s.point.Sum+micros/1e6, 0) {
		return
	}
	// Match in microseconds, as parsed, to retain exact boundary placement.
	i := sort.Search(len(s.ranges), func(i int) bool { return micros <= s.point.Buckets[i].UpperBound*1e6 })
	if i < len(s.ranges) {
		s.ranges[i]++
	}
	s.point.Count++
	s.point.Sum += micros / 1e6
}

func (s *summary) publish() {
	if s == nil {
		return
	}
	// Keep the original integer precision and zero values on idle polls.
	var avg float64
	if s.count > 0 {
		avg = s.sum / s.count
	}
	s.gauge.ObserveFields(
		map[string]float64{"min": math.Trunc(s.min), "max": math.Trunc(s.max), "avg": math.Trunc(avg)},
	)
	if s.histogram != nil {
		// Build the native cumulative point once per poll instead of updating
		// every matching upper bound for each input line.
		var total float64
		for i, n := range s.ranges {
			total += n
			s.point.Buckets[i].CumulativeCount = total
		}
		s.histogram.ObservePoint(s.point)
	}
}
