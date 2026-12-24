// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import (
	"maps"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// MaxScale can report several of these states for a single server.
// https://github.com/mariadb-corporation/MaxScale/blob/f72af9927243f59f2b20cc835273dbe6dc158623/system-test/maxtest/src/maxscales.cc#L43
var serverStates = map[string]string{
	"Master":       "master",
	"Slave":        "slave",
	"Running":      "running",
	"Down":         "down",
	"Maintenance":  "maintenance",
	"Draining":     "draining",
	"Drained":      "drained",
	"Relay Master": "relay_master",
	"Binlog Relay": "binlog_relay",
	"Synced":       "synced",
}

type metrics struct {
	meter             metrix.SnapshotMeter
	uptime            metrix.SnapshotGauge
	threads           metrix.SnapshotMeasureSetGauge
	serverState       metrix.StateSetInstrument
	serverConnections metrix.SnapshotGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")

	// Use a MeasureSet gauge to report gaps even when the first thread list is empty.
	// The template marks the cumulative fields as incremental.
	return metrics{
		meter:  meter,
		uptime: meter.Gauge("uptime"),
		threads: meter.MeasureSetGauge("threads", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{Name: "reads"},
			metrix.MeasureFieldSpec{Name: "writes"},
			metrix.MeasureFieldSpec{Name: "accepts"},
			metrix.MeasureFieldSpec{Name: "errors"},
			metrix.MeasureFieldSpec{Name: "hangups"},
			metrix.MeasureFieldSpec{Name: "sessions"},
			metrix.MeasureFieldSpec{Name: "zombies"},
			metrix.MeasureFieldSpec{Name: "current_fds"},
			metrix.MeasureFieldSpec{Name: "qc_cache_hits"},
			metrix.MeasureFieldSpec{Name: "qc_cache_misses"},
			metrix.MeasureFieldSpec{Name: "qc_cache_inserts"},
			metrix.MeasureFieldSpec{Name: "qc_cache_evictions"},
			metrix.MeasureFieldSpec{Name: "active"},
			metrix.MeasureFieldSpec{Name: "draining"},
			metrix.MeasureFieldSpec{Name: "dormant"},
		)),
		serverState: meter.StateSet("server_state",
			metrix.WithStateSetMode(metrix.ModeBitSet),
			metrix.WithStateSetStates(slices.Sorted(maps.Values(serverStates))...),
		),
		serverConnections: meter.Gauge("server_connections"),
	}
}
