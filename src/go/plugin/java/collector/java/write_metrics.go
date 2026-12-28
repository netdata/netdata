// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"math"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
)

// poolRetirementExports is how many exports without pools prove that the last
// one has closed. The producer exports every second.
const poolRetirementExports = int(host.SourceMaxAge / time.Second)

// writeCycle publishes one cycle. Omitting an entire chart allows the Agent to
// interpolate through missing seconds on recovery. Emit gaps for each previously
// seen signal until its pool disappears from a complete snapshot or the producer
// is revoked.
func (m *collectorMetrics) writeCycle(apps []ingest.Application) {
	exported := make(map[string]ingest.Application, len(apps))
	for _, app := range apps {
		exported[app.Instance] = app
		if seen := m.observed[app.Instance]; seen == nil || seen.application != app.Name {
			m.observed[app.Instance] = &observedSignals{
				application: app.Name,
			}
		}
	}
	for instance, seen := range m.observed {
		labels := m.meter.LabelSet(
			metrix.Label{
				Key:   "application",
				Value: seen.application,
			},
			metrix.Label{
				Key:   "instance",
				Value: instance,
			},
		)
		app := exported[instance]
		m.writeHTTP(labels, seen, app)
		m.writePools(labels, seen, app)
	}
}

// writeJVMs writes a gap while the JVMs of the host are not known.
func (m *collectorMetrics) writeJVMs(application string, jvms *host.JVMs) {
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
	m.jvms.ObserveFields(values, m.meter.LabelSet(metrix.Label{
		Key:   "application",
		Value: application,
	}))
}

func (m *collectorMetrics) writeHTTP(labels metrix.LabelSet, seen *observedSignals, app ingest.Application) {
	if app.HTTPBoundary {
		seen.http, seen.duration = true, true
	}
	var duration *metrix.HistogramPoint
	if app.Interval != nil {
		seen.http = true
		duration = app.Interval.Duration
		seen.duration = seen.duration || duration != nil
	}
	if seen.http {
		m.observeRequests(labels, app.Interval)
	}
	if seen.duration {
		m.observeDuration(labels, duration)
	}
}

func (m *collectorMetrics) writePools(labels metrix.LabelSet, seen *observedSignals, app ingest.Application) {
	if len(app.PoolSamples) == 0 {
		// After the last pool closes the producer unregisters its callback.
		// Retire old IDs only when other exports still advance.
		if app.Interval != nil && len(seen.poolIDs) > 0 {
			seen.exportsWithoutPools++
			if seen.exportsWithoutPools >= poolRetirementExports {
				seen.retiredPoolIDs = seen.poolIDs
				seen.poolIDs = nil
			}
		}
		for _, id := range seen.poolIDs {
			m.observePool(labels, id, nil)
		}
		return
	}
	seen.exportsWithoutPools = 0
	seen.poolIDs = seen.poolIDs[:0]
	for _, pool := range app.PoolSamples {
		seen.poolIDs = append(seen.poolIDs, pool.ID)
		if app.PoolBoundary || slices.Contains(seen.retiredPoolIDs, pool.ID) {
			m.observePool(labels, pool.ID, nil)
		} else {
			m.observePool(labels, pool.ID, &pool)
		}
	}
	seen.retiredPoolIDs = nil
}

// observeRequests writes a gap when there is no interval.
func (m *collectorMetrics) observeRequests(labels metrix.LabelSet, interval *ingest.Interval) {
	requests, serverErrors, unclassified := math.NaN(), math.NaN(), math.NaN()
	if interval != nil {
		requests, unclassified = float64(interval.Requests), float64(interval.Unclassified)
		if interval.Unclassified == 0 {
			serverErrors = float64(interval.Errors)
		}
	}
	m.http.ObserveFields(map[string]metrix.SampleValue{
		"requests":               requests,
		"server_errors":          serverErrors,
		"unclassified_responses": unclassified,
	}, labels)
}

// observeDuration writes a gap when there is no histogram. Snapshot histograms
// cannot carry missing values. Use the same fixed field order as HttpViews,
// converting cumulative buckets to disjoint counts.
func (m *collectorMetrics) observeDuration(labels metrix.LabelSet, h *metrix.HistogramPoint) {
	values := make([]metrix.SampleValue, m.durationFields)
	if h == nil {
		for i := range values {
			values[i] = math.NaN()
		}
	} else {
		var previous float64
		for i, b := range h.Buckets {
			values[i] = b.CumulativeCount - previous
			previous = b.CumulativeCount
		}
		values[len(values)-1] = h.Count - previous
	}
	m.duration.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	}, labels)
}

// observePool writes a gap when there is no sample.
func (m *collectorMetrics) observePool(labels metrix.LabelSet, poolID string, pool *ingest.Pool) {
	active, idle, waiting, limit := math.NaN(), math.NaN(), math.NaN(), math.NaN()
	if pool != nil {
		active, idle = float64(pool.Active), float64(pool.Idle)
		waiting, limit = float64(pool.Waiting), float64(pool.Limit)
	}
	id := m.meter.LabelSet(metrix.Label{
		Key:   "pool_id",
		Value: poolID,
	})
	m.pool.ObserveFields(map[string]metrix.SampleValue{
		"active_connections": active,
		"idle_connections":   idle,
		"pending_requests":   waiting,
		"limit":              limit,
	}, labels, id)
}
