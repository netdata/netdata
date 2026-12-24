// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"math"

	"github.com/axiomhq/hyperloglog"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Accumulate locally while tailing the log. Publish every known total once
// per poll, including idle polls so incremental charts report zero activity.
type metrics struct {
	requests, unmatched, bytesSent         total
	http                                   *httpStats
	cache                                  *cacheStats
	methods, hierarchy, servers, mimeTypes breakdown

	responseTime  metrix.SnapshotMeasureSetGauge
	uniqueClients metrix.SnapshotGauge
	timing        responseTimes
	clients       *hyperloglog.Sketch
}

type total struct {
	value   float64
	counter metrix.SnapshotCounter
}

type breakdown struct {
	counter metrix.SnapshotCounterVec
	totals  map[string]*total
}

type httpStats struct {
	success, bad, redirect, failure float64
	classes                         [7]float64
	byType, byClass                 metrix.SnapshotMeasureSetCounter
	byCode                          metrix.SnapshotCounterVec
	codes                           map[int]*total
}

type cacheStats struct {
	codes, transport, handling, object, source, errors breakdown
}

type responseTimes struct {
	min, max, sum, count float64
}

func newMetrics(meter metrix.SnapshotMeter, sample *logLine) *metrics {
	m := &metrics{}
	m.requests.counter = meter.Counter("requests")
	m.unmatched.counter = meter.Counter("unmatched")
	// The first forwarded request or reply with a MIME type can arrive after Check.
	m.servers = newBreakdown(meter, "server_address", "address")
	m.mimeTypes = newBreakdown(meter, "mime_type", "type")
	if sample.hasRespSize() {
		m.bytesSent.counter = meter.Counter("bytes_sent")
	}
	if sample.hasClientAddress() {
		m.uniqueClients = meter.Gauge("uniq_clients")
	}
	if sample.hasRespTime() {
		m.responseTime = meter.MeasureSetGauge("resp_time", fields("min", "max", "avg"))
	}
	if sample.hasHTTPCode() {
		m.http = &httpStats{
			byType:  meter.MeasureSetCounter("req_type", fields("success", "bad", "redirect", "error")),
			byClass: meter.MeasureSetCounter("http_resp", fields("0xx", "1xx", "2xx", "3xx", "4xx", "5xx", "6xx")),
			byCode:  meter.Vec("code").Counter("http_resp_code"),
			codes:   make(map[int]*total),
		}
	}
	if sample.hasCacheCode() {
		m.cache = &cacheStats{
			codes:     newBreakdown(meter, "cache_result_code", "code"),
			transport: newBreakdown(meter, "cache_transport_tag", "tag"),
			handling:  newBreakdown(meter, "cache_handling_tag", "tag"),
			object:    newBreakdown(meter, "cache_object_tag", "tag"),
			source:    newBreakdown(meter, "cache_load_source_tag", "tag"),
			errors:    newBreakdown(meter, "cache_error_tag", "tag"),
		}
	}
	if sample.hasReqMethod() {
		m.methods = newBreakdown(meter, "req_method", "method")
	}
	if sample.hasHierCode() {
		m.hierarchy = newBreakdown(meter, "hier_code", "code")
	}
	return m
}

func fields(names ...string) metrix.InstrumentOption {
	specs := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		specs[i].Name = name
	}
	return metrix.WithMeasureSetFields(specs...)
}

func newBreakdown(meter metrix.SnapshotMeter, name, label string) breakdown {
	return breakdown{
		counter: meter.Vec(label).Counter(name),
		totals:  make(map[string]*total),
	}
}

func (d breakdown) publish() {
	for _, t := range d.totals {
		t.counter.ObserveTotal(t.value)
	}
}

func (m *metrics) resetPoll() {
	m.timing = responseTimes{}
	if m.uniqueClients != nil {
		m.clients = hyperloglog.New()
	}
}

func (m *metrics) publish() {
	m.requests.counter.ObserveTotal(m.requests.value)
	m.unmatched.counter.ObserveTotal(m.unmatched.value)
	if m.bytesSent.counter != nil {
		m.bytesSent.counter.ObserveTotal(m.bytesSent.value)
	}
	if m.uniqueClients != nil {
		m.uniqueClients.Observe(float64(m.clients.Estimate()))
	}
	if m.responseTime != nil {
		m.timing.publish(m.responseTime)
	}
	if h := m.http; h != nil {
		h.byType.ObserveTotalFields(map[string]float64{
			"success":  h.success,
			"bad":      h.bad,
			"redirect": h.redirect,
			"error":    h.failure,
		})
		h.byClass.ObserveTotalFields(map[string]float64{
			"0xx": h.classes[0],
			"1xx": h.classes[1],
			"2xx": h.classes[2],
			"3xx": h.classes[3],
			"4xx": h.classes[4],
			"5xx": h.classes[5],
			"6xx": h.classes[6],
		})
		for _, t := range h.codes {
			t.counter.ObserveTotal(t.value)
		}
	}
	if cache := m.cache; cache != nil {
		cache.codes.publish()
		cache.transport.publish()
		cache.handling.publish()
		cache.object.publish()
		cache.source.publish()
		cache.errors.publish()
	}
	m.methods.publish()
	m.hierarchy.publish()
	m.servers.publish()
	m.mimeTypes.publish()
}

func (r *responseTimes) add(ms float64) {
	if r.count == 0 {
		r.min, r.max = ms, ms
	} else {
		r.min = min(r.min, ms)
		r.max = max(r.max, ms)
	}
	r.sum += ms
	r.count++
}

func (r responseTimes) publish(gauge metrix.SnapshotMeasureSetGauge) {
	// Squid logs milliseconds. Keep the chart's thousandths of a millisecond
	// precision and publish zeros when this poll has no response times.
	var avg float64
	if r.count > 0 {
		avg = math.Trunc(r.sum / r.count * 1000)
	}
	gauge.ObserveFields(map[string]float64{
		"min": r.min * 1000,
		"max": r.max * 1000,
		"avg": avg,
	})
}
