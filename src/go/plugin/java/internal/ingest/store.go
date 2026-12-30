// SPDX-License-Identifier: GPL-3.0-or-later

// Package ingest validates the private Java exporter protocol. The receiver
// recognizes one process per request and serializes access with admission.
package ingest

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// exportWindow is how long an export stays current, and the longest distance
// between two comparable ones. The SDK exports every second. Round elapsed time
// to the nearest tick. A delayed export cannot be placed in a historical slot by
// a V2 job.
const exportWindow = 1500 * time.Millisecond

// Result counts the data points of one export.
type Result struct {
	Accepted int
	Rejected int
}

// Application is one JVM. Snapshot describes what it reports and Collect
// carries the samples to publish.
type Application struct {
	Name     string
	Instance string

	// Set by Snapshot.
	LastSeen time.Time
	HTTP     string
	Pools    string
	Fresh    bool

	// Set by Collect.
	Interval *Interval
	// PoolSamples has the pools of the export. A pool without a chart is announced
	// while HTTPBoundary holds the export back.
	PoolSamples []Pool
	// HTTPBoundary is set once, before the first Interval. The charts can continue
	// those of an earlier JVM or run of the plugin, so they need an explicit gap first.
	HTTPBoundary bool
	// HasDurations is set when the durations of some requests are known.
	HasDurations bool
}

type appState struct {
	name    string
	http    httpState
	pools   poolState
	pending [2]frame
	// presence is the time of the newest presence measurement.
	presence uint64
	// Set until the signal's first sample since the admission.
	resumeHTTP  bool
	resumePools bool
}

// Store holds the export state of the admitted JVMs. Its caller serializes access.
type Store struct {
	apps map[string]*appState
}

func New() *Store {
	return &Store{
		apps: make(map[string]*appState),
	}
}

// Admit accepts the exports of a JVM from now on. Repeated discovery leaves a current
// export stream and its established baselines intact.
func (s *Store) Admit(instance, application string) {
	if instance == "" || application == "" {
		return
	}
	if a := s.apps[instance]; a == nil || a.name != application {
		s.apps[instance] = &appState{
			name:        application,
			resumeHTTP:  true,
			resumePools: true,
		}
	}
}

func (s *Store) Remove(instance string) { delete(s.apps, instance) }

func (s *Store) Admitted(instance string) bool { return s.apps[instance] != nil }

// Instances lists the admitted JVMs.
func (s *Store) Instances() []string { return slices.Collect(maps.Keys(s.apps)) }

// Snapshot describes the most recent source observations without advancing
// the chart reader. LastSeen survives an outage until the process retires.
func (s *Store) Snapshot(now time.Time, maxAge time.Duration) []Application {
	var out []Application
	for instance, a := range s.apps {
		app := Application{
			Name:     a.name,
			Instance: instance,
			HTTP:     a.http.status(now, maxAge),
			Pools:    a.pools.status(now, maxAge),
		}
		stamp := max(a.http.last.stamp, a.pools.stamp, a.presence)
		if stamp != 0 {
			app.LastSeen = time.Unix(0, int64(stamp))
			app.Fresh = current(stamp, now, maxAge)
		}
		out = append(out, app)
	}
	slices.SortFunc(out, func(a, b Application) int { return strings.Compare(a.Instance, b.Instance) })
	return out
}

// Collect transfers ownership of at most one new export per JVM. Never
// replay the last gauge or a previous second's growth to keep a chart alive.
// It leaves the exports of the excepted instances for a later call.
func (s *Store) Collect(now time.Time, maxAge time.Duration, except ...string) []Application {
	var out []Application
	for instance, a := range s.apps {
		if slices.Contains(except, instance) {
			continue
		}
		app := Application{
			Name:         a.name,
			Instance:     instance,
			HasDurations: a.http.last.hasDurations(),
		}
		if a.resumeHTTP && a.http.last.stamp != 0 {
			app.HTTPBoundary = true
			a.resumeHTTP = false
		}
		a.collectFrame(&app, now, maxAge)
		if len(app.PoolSamples) != 0 {
			a.resumePools = false
		}
		if app.HTTPBoundary || app.Interval != nil || len(app.PoolSamples) > 0 {
			out = append(out, app)
		}
	}
	return out
}

// current reports whether a source time lies within maxAge before now.
func current(stamp uint64, now time.Time, maxAge time.Duration) bool {
	if stamp == 0 || stamp > math.MaxInt64 {
		return false
	}
	elapsed := now.Sub(time.Unix(0, int64(stamp)))
	return elapsed >= 0 && elapsed < maxAge
}

// Ingest validates complete snapshots independently. A missing HTTP stream
// makes the aggregate ambiguous, but cannot invalidate pool measurements.
func (s *Store) Ingest(
	instance string,
	req *collectorv1.ExportMetricsServiceRequest,
	now time.Time,
) (Result, error) {
	var result Result
	app := s.apps[instance]
	if app == nil {
		return result, fmt.Errorf("unexpected Java process")
	}
	if !validResource(req.GetResourceMetrics()) {
		return result, fmt.Errorf("unexpected Java resource")
	}
	var http httpExport
	var pools poolExport
	for _, scope := range req.ResourceMetrics[0].GetScopeMetrics() {
		for _, metric := range scope.GetMetrics() {
			switch metric.GetName() {
			case metricHTTPSummary:
				http.add(scope, metric, now)
			case metricPoolConnections, metricPoolLimit, metricPoolPending:
				pools.add(scope, metric, now)
			case metricPresence:
				if stamp, ok := presenceTime(scope, metric, now); ok {
					app.presence = max(app.presence, stamp)
					result.Accepted++
				} else {
					result.Rejected += max(1, pointCount(metric))
				}
			}
		}
	}
	// A new baseline governs later comparisons. It cannot retroactively
	// invalidate a complete interval in a preceding export.
	app.enqueue(frame{
		interval:  app.http.update(http, &result),
		pools:     app.pools.update(pools, &result),
		poolStamp: pools.stamp,
	}, now)
	if result.Rejected != 0 {
		return result, fmt.Errorf("rejected %d unsupported or inconsistent Java data points", result.Rejected)
	}
	return result, nil
}

// validResource expects a resource without attributes, as ProcessIdentity leaves it.
// The receiver knows the process already.
func validResource(resources []*metricsv1.ResourceMetrics) bool {
	if len(resources) != 1 || resources[0].GetSchemaUrl() != "" {
		return false
	}
	resource := resources[0].GetResource()
	return len(resource.GetAttributes()) == 0 && resource.GetDroppedAttributesCount() == 0
}

// pointCount also counts the points of metric types that are not accepted.
func pointCount(m *metricsv1.Metric) int {
	switch v := m.Data.(type) {
	case *metricsv1.Metric_Gauge:
		return len(v.Gauge.GetDataPoints())
	case *metricsv1.Metric_Sum:
		return len(v.Sum.GetDataPoints())
	case *metricsv1.Metric_Histogram:
		return len(v.Histogram.GetDataPoints())
	case *metricsv1.Metric_ExponentialHistogram:
		return len(v.ExponentialHistogram.GetDataPoints())
	case *metricsv1.Metric_Summary:
		return len(v.Summary.GetDataPoints())
	}
	return 0
}
