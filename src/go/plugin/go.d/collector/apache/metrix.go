// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Only snapshot MeasureSet gauges can emit a gap on the first poll after
// detection. The two cumulative totals use incremental charts in charts.yaml.
type statusMetrics struct {
	workers     metrix.SnapshotMeasureSetGauge
	scoreboard  metrix.SnapshotMeasureSetGauge
	connections metrix.SnapshotMeasureSetGauge
	async       metrix.SnapshotMeasureSetGauge
	extended    metrix.SnapshotMeasureSetGauge
}

func newStatusMetrics(store metrix.CollectorStore) statusMetrics {
	meter := store.Write().SnapshotMeter("")
	gauge := func(name string, fields ...string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}

	var states [len(scoreboardStates)]string
	for i, state := range scoreboardStates {
		states[i] = state.name
	}
	return statusMetrics{
		workers:     gauge("workers", "idle", "busy"),
		scoreboard:  gauge("scoreboard", states[:]...),
		connections: gauge("connections", "total"),
		async:       gauge("async", "keepalive", "closing", "writing"),
		extended:    gauge("extended", "accesses", "kbytes", "req_per_sec", "bytes_per_sec", "bytes_per_req", "uptime"),
	}
}

func (m *statusMetrics) write(s *serverStatus, charts *chartSelection) {
	m.workers.ObserveFields(map[string]float64{
		"idle": reading(s.IdleWorkers),
		"busy": reading(s.BusyWorkers),
	})

	counts := s.Scoreboard
	if counts == nil {
		counts = new(scoreboard)
		for i := range counts {
			counts[i] = math.NaN()
		}
	}
	m.scoreboard.ObservePoint(metrix.MeasureSetPoint{Values: counts[:]})

	if charts.connections {
		m.connections.ObserveFields(map[string]float64{"total": reading(s.ConnsTotal)})
	}
	if charts.async {
		m.async.ObserveFields(map[string]float64{
			"keepalive": reading(s.ConnsAsyncKeepAlive),
			"closing":   reading(s.ConnsAsyncClosing),
			"writing":   reading(s.ConnsAsyncWriting),
		})
	}
	if charts.extended {
		m.extended.ObserveFields(map[string]float64{
			"accesses":      reading(s.TotalAccesses),
			"kbytes":        reading(s.TotalKBytes),
			"req_per_sec":   reading(s.ReqPerSec),
			"bytes_per_sec": reading(s.BytesPerSec),
			"bytes_per_req": reading(s.BytesPerReq),
			"uptime":        reading(s.Uptime),
		})
	}
}

func reading(v *int64) float64 {
	if v == nil {
		return math.NaN()
	}
	return float64(*v)
}
