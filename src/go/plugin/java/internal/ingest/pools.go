// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import (
	"cmp"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"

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

	// maxPoolName is the number of characters that PoolObserver sends, too.
	maxPoolName = 128

	// notReported marks a pool field that the export has not carried yet.
	notReported = -1
)

type Pool struct {
	// ID is random. A pool gets it when the agent observes it first.
	ID string
	// Label names the pool in the charts of its JVM. A pool with the same name has the
	// same label after a restart.
	Label   string
	Active  int64
	Idle    int64
	Waiting int64
	Limit   int64
	// name is empty when the agent does not report it.
	name string
}

// poolExport is the HikariCP part of one export.
type poolExport struct {
	pools map[string]*Pool
	// stamp is the time shared by all points.
	stamp    uint64
	rows     int
	invalid  bool
	late     bool
	overflow bool
}

type poolState struct {
	stamp  uint64
	reason string
	// labels has the labels of the pools in the last export by pool ID.
	labels map[string]string
}

func (e *poolExport) add(scope *metricsv1.ScopeMetrics, m *metricsv1.Metric, now time.Time) {
	e.rows += max(1, pointCount(m))
	if !validPoolMetric(scope, m) {
		e.invalid = true
		return
	}
	for _, p := range m.GetGauge().GetDataPoints() {
		if delayed(p.GetTimeUnixNano(), now) {
			e.late = true
			return
		}
		if !current(p.GetTimeUnixNano(), now, maxDelay) || p.Flags != 0 || p.StartTimeUnixNano > p.TimeUnixNano ||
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
	id, state, name, named := poolAttributes(p.Attributes)
	expected := 1
	switch {
	case metric == metricPoolConnections:
		if state != "active" && state != "idle" {
			return false
		}
		expected++
	case metric == metricPoolLimit && named:
		// A JVM keeps its agent across updates of Netdata, and older ones send no name.
		expected++
	}
	if len(p.Attributes) != expected {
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
	if named {
		pool.name = name
	}
	return true
}

func poolAttributes(attrs []*commonv1.KeyValue) (id, state, name string, named bool) {
	for _, attr := range attrs {
		switch attr.GetKey() {
		case "pool.id":
			id = attr.GetValue().GetStringValue()
		case "state":
			state = attr.GetValue().GetStringValue()
		case "pool.name":
			name, named = attr.GetValue().GetStringValue(), true
		}
	}
	return id, state, name, named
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
			e.invalid = !e.late
			break
		}
		samples = append(samples, *pool)
	}
	if e.invalid || e.late || e.stamp <= s.stamp {
		result.Rejected += e.rows
		s.reason = reasonLate
		if e.invalid {
			s.reason = reasonInvalid
		}
		return nil
	}
	result.Accepted += e.rows
	s.stamp = e.stamp
	s.label(samples)
	s.reason = fmt.Sprintf("Collecting · pools: %d", len(samples))
	if e.overflow {
		s.reason += ", more are not monitored"
	}
	return samples
}

// label names the pools of an accepted export. A pool keeps its label as long as it
// exists. When other pools would share its chart, a new one gets a part of its ID, too.
func (s *poolState) label(pools []Pool) {
	labels := make(map[string]string, len(pools))
	claims := make(map[string]int, len(pools))
	taken := make(map[string]bool, len(pools))
	for i := range pools {
		pool := &pools[i]
		if label, ok := s.labels[pool.ID]; ok {
			pool.Label = label
			taken[chartForm(label)] = true
		}
		claims[chartForm(cmp.Or(pool.Label, pool.label()))]++
	}
	for i := range pools {
		pool := &pools[i]
		if pool.Label == "" {
			pool.Label = pool.label()
			if claims[chartForm(pool.Label)] > 1 {
				pool.Label += "-" + pool.ID[:8]
			}
			if taken[chartForm(pool.Label)] {
				pool.Label = pool.ID
			}
			taken[chartForm(pool.Label)] = true
		}
		labels[pool.ID] = pool.Label
	}
	s.labels = labels
}

// label returns the name without what a chart label cannot have, or the ID.
func (p *Pool) label() string {
	name := []rune(p.name)
	name = name[:min(len(name), maxPoolName)]
	for i, r := range name {
		if !unicode.IsPrint(r) || strings.ContainsRune(`'"\`, r) {
			name[i] = '_'
		}
	}
	if label := strings.TrimSpace(string(name)); label != "" {
		return label
	}
	return p.ID
}

// chartForm returns what the ID of a chart certainly keeps of a label. The Agent
// replaces many other characters, and several of them can become one.
func chartForm(label string) string {
	return strings.Join(strings.FieldsFunc(label, func(r rune) bool {
		return r != '-' && (r >= unicode.MaxASCII || !unicode.IsLetter(r) && !unicode.IsDigit(r))
	}), "_")
}

func (s *poolState) status(now time.Time, maxAge time.Duration) string {
	if s.stamp != 0 && !current(s.stamp, now, maxAge) {
		return "No current data"
	}
	if s.reason == "" {
		return "No pools yet"
	}
	return s.reason
}
