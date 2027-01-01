// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"math"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// poolRetirementExports is how many exports without pools prove that the last
// one has closed. The producer exports every second.
const poolRetirementExports = int(host.SourceMaxAge / time.Second)

// observedJVM remembers which charts of a JVM exist. The first write of each chart is a
// gap. The chart can continue the one of an earlier JVM, and the Agent would otherwise
// draw a line from its last value.
type observedJVM struct {
	labels    metrix.LabelSet
	http      bool
	active    bool
	durations bool
	// unclassified is set after the first response without a status code. This chart is
	// one second late, so the gap before its first value hides no response.
	unclassified     bool
	lateUnclassified metrix.SampleValue
	// pools has the labels of the pools.
	pools []string
	// exportsWithoutPools counts successive HTTP exports that carried no pool.
	exportsWithoutPools int
}

// forget ends the charts of JVMs that are not monitored anymore.
func (m *collectorMetrics) forget(instances []string) {
	for _, instance := range instances {
		if seen := m.observed[instance]; seen != nil {
			// This chart is one second late, so its last value is still missing.
			m.writeUnclassified(seen, nil)
		}
		delete(m.observed, instance)
	}
}

// contexts returns the contexts of the charts of each JVM, by instance.
func (m *collectorMetrics) contexts() map[string][]string {
	contexts := make(map[string][]string, len(m.observed))
	for instance, seen := range m.observed {
		contexts[instance] = seen.contexts()
	}
	return contexts
}

func (seen *observedJVM) contexts() []string {
	var contexts []string
	if seen.http {
		contexts = append(contexts, "java.http_requests", "java.http_server_errors", "java.http_client_errors")
	}
	if seen.active {
		contexts = append(contexts, "java.http_active_requests")
	}
	if seen.unclassified {
		contexts = append(contexts, "java.http_unclassified_responses")
	}
	if seen.durations {
		contexts = append(contexts, "java.http_latency", "java.http_request_duration")
	}
	if len(seen.pools) > 0 {
		contexts = append(contexts, "java.pool_connections", "java.pool_pending_requests")
	}
	return contexts
}

// writeCycle publishes one cycle. Omitting an entire chart allows the Agent to
// interpolate through missing seconds on recovery. Emit gaps for each previously
// seen signal until its pool disappears from a complete snapshot or the producer
// is revoked.
func (m *collectorMetrics) writeCycle(exports []host.Export) {
	exported := make(map[string]ingest.Application, len(exports))
	for _, export := range exports {
		exported[export.Instance] = export.Application
		if m.observed[export.Instance] == nil {
			m.observed[export.Instance] = &observedJVM{
				labels: m.jvmLabels(export),
			}
		}
	}
	for instance, seen := range m.observed {
		app := exported[instance]
		m.writeHTTP(seen, app)
		m.writeActive(seen, app.ActiveRequests)
		m.writePools(seen, app)
	}
}

// jvmLabels has the same service as the passive JVM charts of apps.plugin.
func (m *collectorMetrics) jvmLabels(export host.Export) metrix.LabelSet {
	labels := []metrix.Label{
		{Key: "application", Value: export.Name},
		{Key: "jvm", Value: export.JVM},
	}
	return m.meter.LabelSet(appendOwner(labels, "service_name", export.Service, export.Account)...)
}

// appendOwner adds the service, or the account outside a service. The Agent would show an
// empty label as "[none]".
func appendOwner(labels []metrix.Label, serviceKey, service, account string) []metrix.Label {
	if service != "" {
		return append(labels, metrix.Label{Key: serviceKey, Value: service})
	}
	return append(labels, metrix.Label{Key: "account", Value: account})
}

// writeJVMs writes a gap while the JVMs of the host are not known.
func (m *collectorMetrics) writeJVMs(app jvm.Application, jvms *host.JVMs) {
	values := map[string]metrix.SampleValue{
		"collecting": math.NaN(),
		"no_data":    math.NaN(),
		"waiting":    math.NaN(),
		"refused":    math.NaN(),
		"not_loaded": math.NaN(),
	}
	if jvms != nil {
		values["collecting"] = float64(jvms.Collecting)
		values["no_data"] = float64(jvms.NoData)
		values["waiting"] = float64(jvms.Waiting)
		values["refused"] = float64(jvms.Refused)
		values["not_loaded"] = float64(jvms.NotLoaded)
	}
	labels := []metrix.Label{{Key: "application", Value: app.Name}}
	m.jvms.ObserveFields(values, m.meter.LabelSet(appendOwner(labels, "service", app.Service, app.Account)...))
}

func (m *collectorMetrics) writeHTTP(seen *observedJVM, app ingest.Application) {
	interval := app.Interval
	if app.HTTPBoundary {
		seen.http = true
	}
	if !seen.http {
		return
	}
	m.observeRequests(seen.labels, interval)
	m.writeUnclassified(seen, interval)

	known := interval
	if !seen.durations {
		known = nil
	}
	seen.durations = seen.durations || app.HasDurations
	if seen.durations {
		m.observeLatency(seen.labels, known)
		m.observeDuration(seen.labels, known)
	}
}

// writeActive creates no chart for a JVM with an earlier version of the agent, which doesn't
// report these requests.
func (m *collectorMetrics) writeActive(seen *observedJVM, active *int64) {
	requests := math.NaN()
	if active != nil && seen.active {
		requests = float64(*active)
	}
	seen.active = seen.active || active != nil
	if seen.active {
		m.active.ObserveFields(map[string]metrix.SampleValue{
			"requests": requests,
		}, seen.labels)
	}
}

func (m *collectorMetrics) writeUnclassified(seen *observedJVM, interval *ingest.Interval) {
	responses := math.NaN()
	if interval != nil {
		responses = perSecond(interval.Unclassified, interval)
	}
	if !seen.unclassified {
		if interval == nil || interval.Unclassified == 0 {
			return
		}
		seen.unclassified, seen.lateUnclassified = true, math.NaN()
	}
	m.unclassified.ObserveFields(map[string]metrix.SampleValue{
		"responses": seen.lateUnclassified,
	}, seen.labels)
	seen.lateUnclassified = responses
}

func (m *collectorMetrics) writePools(seen *observedJVM, app ingest.Application) {
	if len(app.PoolSamples) == 0 {
		// After the last pool closes the producer unregisters its callback.
		// Retire old pools only when other exports still advance.
		if app.Interval != nil && len(seen.pools) > 0 {
			seen.exportsWithoutPools++
			if seen.exportsWithoutPools >= poolRetirementExports {
				seen.pools = nil
			}
		}
		for _, label := range seen.pools {
			m.observePool(seen.labels, label, nil)
		}
		return
	}
	seen.exportsWithoutPools = 0
	pools := make([]string, 0, len(app.PoolSamples))
	for _, pool := range app.PoolSamples {
		pools = append(pools, pool.Label)
		if slices.Contains(seen.pools, pool.Label) {
			m.observePool(seen.labels, pool.Label, &pool)
		} else {
			m.observePool(seen.labels, pool.Label, nil)
		}
	}
	seen.pools = pools
}

// observeRequests writes a gap when there is no interval. An unknown status is not a
// measured zero, so it leaves a gap in the errors.
func (m *collectorMetrics) observeRequests(labels metrix.LabelSet, interval *ingest.Interval) {
	requests, clientErrors, serverErrors := math.NaN(), math.NaN(), math.NaN()
	if interval != nil {
		requests = perSecond(interval.Requests, interval)
		if interval.Unclassified == 0 {
			clientErrors = perSecond(interval.ClientErrors, interval)
			serverErrors = perSecond(interval.ServerErrors, interval)
		}
	}
	m.http.ObserveFields(map[string]metrix.SampleValue{
		"requests":      requests,
		"client_errors": clientErrors,
		"server_errors": serverErrors,
	}, labels)
}

func perSecond(count uint64, interval *ingest.Interval) float64 {
	return float64(count) / interval.Seconds
}

func (m *collectorMetrics) observeLatency(labels metrix.LabelSet, interval *ingest.Interval) {
	average, p95 := math.NaN(), math.NaN()
	if interval != nil {
		average, p95 = latency(interval.Duration)
	}
	m.latency.ObserveFields(map[string]metrix.SampleValue{
		"average": 1000 * average,
		"p95":     1000 * p95,
	}, labels)
}

// latency returns the average and the estimated 95th percentile in seconds. Without
// requests both are gaps.
func latency(h *metrix.HistogramPoint) (average, p95 float64) {
	if h == nil || h.Count == 0 {
		return math.NaN(), math.NaN()
	}
	average = h.Sum / h.Count
	p95, limited := percentile95(h)
	// No request takes longer than all of them together.
	p95 = min(p95, h.Sum)
	if h.Count < 20 || !limited {
		// It is the slowest request then, or only its lower limit is known. An average above it is closer.
		p95 = max(p95, average)
	}
	return average, p95
}

// percentile95 estimates the duration that 95 % of the requests do not exceed. It assumes
// that the requests are spread evenly over their range. The last range has no upper bound,
// so its lower one stands for it, and limited is false.
func percentile95(h *metrix.HistogramPoint) (duration float64, limited bool) {
	rank := 0.95 * h.Count
	var lower, below float64
	for _, b := range h.Buckets {
		if b.CumulativeCount >= rank {
			return lower + (b.UpperBound-lower)*(rank-below)/(b.CumulativeCount-below), true
		}
		lower, below = b.UpperBound, b.CumulativeCount
	}
	return lower, false
}

// observeDuration writes a gap when there is no histogram. Snapshot histograms
// cannot carry missing values. Use the same fixed field order as HttpViews,
// converting cumulative buckets to disjoint counts.
func (m *collectorMetrics) observeDuration(labels metrix.LabelSet, interval *ingest.Interval) {
	values := make([]metrix.SampleValue, m.durationFields)
	if interval == nil || interval.Duration == nil {
		for i := range values {
			values[i] = math.NaN()
		}
	} else {
		h := interval.Duration
		var previous float64
		for i, b := range h.Buckets {
			values[i] = (b.CumulativeCount - previous) / interval.Seconds
			previous = b.CumulativeCount
		}
		values[len(values)-1] = (h.Count - previous) / interval.Seconds
	}
	m.duration.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	}, labels)
}

// observePool writes a gap when there is no sample.
func (m *collectorMetrics) observePool(labels metrix.LabelSet, label string, pool *ingest.Pool) {
	active, idle, waiting, limit := math.NaN(), math.NaN(), math.NaN(), math.NaN()
	if pool != nil {
		active, idle = float64(pool.Active), float64(pool.Idle)
		waiting, limit = float64(pool.Waiting), float64(pool.Limit)
	}
	m.pool.ObserveFields(map[string]metrix.SampleValue{
		"active_connections": active,
		"idle_connections":   idle,
		"pending_requests":   waiting,
		"limit":              limit,
	}, labels, m.meter.LabelSet(metrix.Label{
		Key:   "pool",
		Value: label,
	}))
}
