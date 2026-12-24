// SPDX-License-Identifier: GPL-3.0-or-later

package zookeeper

import (
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type serverMetrics struct {
	state metrix.StateSetInstrument
	// observe has a function for every charted number, by name, that records its value.
	observe map[string]func(value metrix.SampleValue, labels ...metrix.LabelSet)
}

func newServerMetrics(store metrix.CollectorStore) *serverMetrics {
	meter := store.Write().SnapshotMeter("")
	m := &serverMetrics{
		state:   meter.StateSet(serverStateStat, metrix.WithStateSetStates(serverStates...)),
		observe: make(map[string]func(metrix.SampleValue, ...metrix.LabelSet)),
	}
	for _, name := range counterStats {
		m.observe[name] = meter.Counter(name).ObserveTotal
	}
	for _, name := range gaugeStats {
		m.observe[name] = meter.Gauge(name).Observe
	}
	for _, name := range latencyStats {
		m.observe[name] = meter.Gauge(name, metrix.WithFloat(true)).Observe
	}
	return m
}

func (m *serverMetrics) write(stats *serverStats) {
	if stats.state != "" {
		m.state.ObserveStateSet(serverStatePoint(stats.state))
	}
	for name, value := range stats.values {
		m.observe[name](value)
	}
}

// serverStatePoint has no active state for a state without a dimension, such as "read-only": the metric store rejects
// unknown states.
func serverStatePoint(state string) metrix.StateSetPoint {
	if !slices.Contains(serverStates, state) {
		return metrix.StateSetPoint{}
	}
	return metrix.StateSetPoint{
		States: map[string]bool{state: true},
	}
}
