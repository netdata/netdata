// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
)

const (
	metricPoolConnections = "netdata.hikari.connections"
	metricPoolLimit       = "netdata.hikari.limit"
	metricPoolPending     = "netdata.hikari.pending_requests"

	poolScope = "org.netdata.hikari"

	// Match PoolObserver's registration budget even across class loaders.
	maxPools = 16
	// overflowPoolID marks an export whose producer has reached that budget.
	overflowPoolID = "overflow"

	// notReported marks a pool field that the export has not carried yet.
	notReported = -1
)

type Pool struct {
	ID      string
	Active  int64
	Idle    int64
	Waiting int64
	Limit   int64
}

// poolExport is the HikariCP part of one export.
type poolExport struct {
	pools map[string]*Pool
	// stamp is the time shared by all points.
	stamp    uint64
	rows     int
	invalid  bool
	overflow bool
}

type poolState struct {
	stamp  uint64
	reason string
}

func (e *poolExport) add(scope *metricsv1.ScopeMetrics, m *metricsv1.Metric, now time.Time) {
	e.rows += max(1, pointCount(m))
	if !validPoolMetric(scope, m) {
		e.invalid = true
		return
	}
	for _, p := range m.GetGauge().GetDataPoints() {
		if !current(p.GetTimeUnixNano(), now, exportWindow) || p.Flags != 0 || p.StartTimeUnixNano > p.TimeUnixNano ||
			e.stamp != 0 && e.stamp != p.TimeUnixNano || !e.record(m.Name, p) {
			e.invalid = true
			return
		}
		e.stamp = p.TimeUnixNano
	}
}

func validPoolMetric(scope *metricsv1.ScopeMetrics, m *metricsv1.Metric) bool {
	unit := "{connection}"
	if m.GetName() == metricPoolPending {
		unit = "{request}"
	}
	source := scope.GetScope()
	return source.GetName() == poolScope && source.GetVersion() == "" && scope.GetSchemaUrl() == "" &&
		len(source.GetAttributes()) == 0 && source.GetDroppedAttributesCount() == 0 &&
		m.GetUnit() == unit && len(m.GetGauge().GetDataPoints()) != 0
}

func (e *poolExport) record(metric string, p *metricsv1.NumberDataPoint) bool {
	value, ok := p.Value.(*metricsv1.NumberDataPoint_AsInt)
	if !ok || value.AsInt < 0 || value.AsInt > math.MaxInt32 {
		return false
	}
	id, state := poolAttributes(p.Attributes)
	if metric == metricPoolConnections {
		if len(p.Attributes) != 2 || (state != "active" && state != "idle") {
			return false
		}
	} else if len(p.Attributes) != 1 {
		return false
	}
	if id == overflowPoolID && metric == metricPoolLimit && value.AsInt == 1 && !e.overflow {
		e.overflow = true
		return true
	}
	pool := e.pool(id)
	if pool == nil {
		return false
	}
	field := pool.field(metric, state)
	if *field != notReported {
		return false
	}
	*field = value.AsInt
	return true
}

func poolAttributes(attrs []*commonv1.KeyValue) (id, state string) {
	for _, attr := range attrs {
		switch attr.GetKey() {
		case "pool.id":
			id = attr.GetValue().GetStringValue()
		case "state":
			state = attr.GetValue().GetStringValue()
		}
	}
	return id, state
}

// pool returns nil for a malformed ID and for a pool beyond the budget.
func (e *poolExport) pool(id string) *Pool {
	if pool := e.pools[id]; pool != nil {
		return pool
	}
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 || parsed.String() != id ||
		len(e.pools) >= maxPools {
		return nil
	}
	pool := &Pool{
		ID:      id,
		Active:  notReported,
		Idle:    notReported,
		Waiting: notReported,
		Limit:   notReported,
	}
	if e.pools == nil {
		e.pools = make(map[string]*Pool)
	}
	e.pools[id] = pool
	return pool
}

func (p *Pool) field(metric, state string) *int64 {
	switch {
	case metric == metricPoolPending:
		return &p.Waiting
	case metric == metricPoolLimit:
		return &p.Limit
	case state == "active":
		return &p.Active
	default:
		return &p.Idle
	}
}

// complete reports whether every field arrived. A pool always has a maximum size.
func (p *Pool) complete() bool {
	return p.Active != notReported && p.Idle != notReported && p.Waiting != notReported && p.Limit > 0
}

func (s *poolState) update(e poolExport, result *Result) []Pool {
	if e.rows == 0 {
		return nil
	}
	samples := make([]Pool, 0, len(e.pools))
	for _, pool := range e.pools {
		if !pool.complete() {
			e.invalid = true
			break
		}
		samples = append(samples, *pool)
	}
	if e.invalid || e.stamp <= s.stamp {
		result.Rejected += e.rows
		s.reason = "Invalid, late or incomplete pool export"
		return nil
	}
	result.Accepted += e.rows
	s.stamp = e.stamp
	s.reason = fmt.Sprintf("%d observed", len(samples))
	if e.overflow {
		s.reason += " (pool limit reached)"
	}
	return samples
}

func (s *poolState) status(now time.Time, maxAge time.Duration) string {
	if s.stamp != 0 && !current(s.stamp, now, maxAge) {
		return "Stale pool data"
	}
	if s.reason == "" {
		return "Not observed"
	}
	return s.reason
}
