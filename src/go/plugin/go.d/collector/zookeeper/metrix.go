// SPDX-License-Identifier: GPL-3.0-or-later

package zookeeper

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

var readingFields = []string{
	"outstanding_requests", "min_latency", "avg_latency", "max_latency",
	"stale_requests", "stale_requests_dropped",
	"num_alive_connections", "connection_drop_count", "connection_rejected", "auth_failed_count", "global_sessions",
	"throttled_ops", "packets_received", "packets_sent",
	"open_file_descriptor_count", "znode_count", "ephemerals_count", "watch_count", "approximate_data_size", "uptime",
}

var serverStates = []string{"leader", "follower", "observer", "standalone"}

type zkMetrics struct {
	readings           metrix.SnapshotMeasureSetGauge
	serverState        metrix.SnapshotMeasureSetGauge
	maxFileDescriptors metrix.SnapshotGauge
}

// Measure sets keep all static dimensions present even on the first partial reply.
// Missing fields are gaps, including totals charted as incremental in charts.yaml.
func newMetrics(store metrix.CollectorStore) zkMetrics {
	meter := store.Write().SnapshotMeter("")
	return zkMetrics{
		readings:           meter.MeasureSetGauge("zk", measureFields(readingFields)),
		serverState:        meter.MeasureSetGauge("zk_server_state", measureFields(serverStates)),
		maxFileDescriptors: meter.Gauge("zk_max_file_descriptor_count"),
	}
}

func measureFields(names []string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i].Name = name
	}
	return metrix.WithMeasureSetFields(fields...)
}

func (m zkMetrics) observe(stats *mntrStats) {
	m.readings.ObserveFields(stats.readings)

	// An unknown role clears every flag. An omitted role leaves every flag unmeasured.
	states := make(map[string]float64, len(serverStates))
	for _, state := range serverStates {
		switch stats.serverState {
		case "":
			states[state] = math.NaN()
		case state:
			states[state] = 1
		default:
			states[state] = 0
		}
	}
	m.serverState.ObserveFields(states)

	// A missing chart variable must not overwrite the last reported limit.
	if !math.IsNaN(stats.maxFileDescriptors) {
		m.maxFileDescriptors.Observe(stats.maxFileDescriptors)
	}
}
