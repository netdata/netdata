// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"math"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/ingest"
)

// Omitting an entire chart allows the Agent to interpolate through missing
// seconds on recovery. Emit gaps for each previously seen signal until its
// pool disappears from a complete snapshot or the producer is revoked.
func (m instruments) writeCycle(apps []ingest.Application) {
	frames := make(map[string]ingest.Application, len(apps))
	for _, app := range apps {
		frames[app.Instance] = app
		if m.observed[app.Instance] == nil {
			m.observed[app.Instance] = &observedSignals{application: app.Application}
		}
	}
	for instance, seen := range m.observed {
		app := frames[instance]
		labels := m.meter.LabelSet(metrix.Label{Key: "application", Value: seen.application}, metrix.Label{Key: "instance", Value: instance})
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
			m.writeHTTP(labels, app.Interval)
		}
		if seen.duration {
			m.writeDuration(labels, duration)
		}
		if len(app.PoolSamples) == 0 {
			// After the last pool closes the producer unregisters its callback.
			// Retire old IDs only when other exports still advance.
			if app.Interval != nil && len(seen.poolIDs) > 0 {
				seen.httpOnly++
				if seen.httpOnly >= int(sourceMaxAge/time.Second) {
					seen.retiredPools = seen.poolIDs
					seen.poolIDs = nil
				}
			}
			for _, id := range seen.poolIDs {
				m.writePool(labels, id, nil)
			}
			continue
		}
		seen.httpOnly = 0
		seen.poolIDs = seen.poolIDs[:0]
		for _, pool := range app.PoolSamples {
			seen.poolIDs = append(seen.poolIDs, pool.ID)
			if app.PoolBoundary || slices.Contains(seen.retiredPools, pool.ID) {
				m.writePool(labels, pool.ID, nil)
			} else {
				m.writePool(labels, pool.ID, &pool)
			}
		}
		seen.retiredPools = nil
	}
}

func (m instruments) writeHTTP(labels metrix.LabelSet, v *ingest.Interval) {
	requests, errors, unknown := math.NaN(), math.NaN(), math.NaN()
	if v != nil {
		requests, unknown = float64(v.Requests), float64(v.Unclassified)
		if v.Unclassified == 0 {
			errors = float64(v.Errors)
		}
	}
	m.http.ObserveFields(map[string]metrix.SampleValue{
		"requests": requests, "server_errors": errors, "unclassified_responses": unknown,
	}, labels)
}

func (m instruments) writePool(labels metrix.LabelSet, poolID string, p *ingest.Pool) {
	active, idle, pending, limit := math.NaN(), math.NaN(), math.NaN(), math.NaN()
	if p != nil {
		active, idle, pending, limit = float64(p.Active), float64(p.Idle), float64(p.Waiting), float64(p.Limit)
	}
	id := m.meter.LabelSet(metrix.Label{Key: "pool_id", Value: poolID})
	m.pool.ObserveFields(map[string]metrix.SampleValue{
		"active_connections": active, "idle_connections": idle,
		"pending_requests": pending, "limit": limit,
	}, labels, id)
}

// Snapshot histograms cannot carry missing values. Use the same fixed field
// order as HttpViews, converting cumulative buckets to disjoint counts.
func (m instruments) writeDuration(labels metrix.LabelSet, h *metrix.HistogramPoint) {
	values := make([]metrix.SampleValue, m.bucketCount)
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
	m.duration.ObservePoint(metrix.MeasureSetPoint{Values: values}, labels)
}
