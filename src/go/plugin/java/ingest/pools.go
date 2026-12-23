// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	metricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// Match PoolObserver's registration budget even across class loaders.
const maxPools = 16

type Pool struct {
	ID                           string
	Active, Idle, Waiting, Limit int64
}

type poolExport struct {
	pools             map[string]*Pool
	stamp             uint64
	rows              int
	invalid, overflow bool
}

type poolState struct {
	stamp  uint64
	reason string
}

func (e *poolExport) add(scope *metricsv1.ScopeMetrics, m *metricsv1.Metric, now time.Time) {
	source := scope.GetScope()
	points := m.GetGauge().GetDataPoints()
	e.rows += max(1, pointCount(m))
	unit := "{connection}"
	if m.Name == "netdata.hikari.pending_requests" {
		unit = "{request}"
	}
	if source.GetName() != "org.netdata.hikari" || source.Version != "" || scope.SchemaUrl != "" ||
		len(source.Attributes) != 0 || source.DroppedAttributesCount != 0 || m.Unit != unit || len(points) == 0 {
		e.invalid = true
		return
	}
	if e.pools == nil {
		e.pools = make(map[string]*Pool)
	}
	for _, p := range points {
		if !current(p.GetTimeUnixNano(), now, gap) || p.Flags != 0 || p.StartTimeUnixNano > p.TimeUnixNano ||
			e.stamp != 0 && e.stamp != p.TimeUnixNano || !e.record(m.Name, p) {
			e.invalid = true
			return
		}
		e.stamp = p.TimeUnixNano
	}
}

func (e *poolExport) record(metric string, p *metricsv1.NumberDataPoint) bool {
	value, ok := p.Value.(*metricsv1.NumberDataPoint_AsInt)
	if !ok || value.AsInt < 0 || value.AsInt > math.MaxInt32 {
		return false
	}
	var id, state string
	for _, attr := range p.Attributes {
		switch attr.GetKey() {
		case "pool.id":
			id = attr.GetValue().GetStringValue()
		case "state":
			state = attr.GetValue().GetStringValue()
		}
	}
	if metric == "netdata.hikari.connections" {
		if len(p.Attributes) != 2 || (state != "active" && state != "idle") {
			return false
		}
	} else if len(p.Attributes) != 1 {
		return false
	}
	if id == "overflow" && metric == "netdata.hikari.limit" && value.AsInt == 1 && !e.overflow {
		e.overflow = true
		return true
	}
	pool := e.pools[id]
	if pool == nil {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 || parsed.String() != id || len(e.pools) >= maxPools {
			return false
		}
		pool = &Pool{ID: id, Active: -1, Idle: -1, Waiting: -1, Limit: -1}
		e.pools[id] = pool
	}
	field := &pool.Limit
	switch metric {
	case "netdata.hikari.connections":
		if state == "active" {
			field = &pool.Active
		} else {
			field = &pool.Idle
		}
	case "netdata.hikari.pending_requests":
		field = &pool.Waiting
	}
	if *field != -1 {
		return false
	}
	*field = value.AsInt
	return true
}

func (s *poolState) update(e poolExport, result *Result) []Pool {
	if e.rows == 0 {
		return nil
	}
	samples := make([]Pool, 0, len(e.pools))
	for _, pool := range e.pools {
		if pool.Active < 0 || pool.Idle < 0 || pool.Waiting < 0 || pool.Limit <= 0 {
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
