// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

var mainFields = []string{
	"sess_conn", "sess_dropped", "client_req",
	"cache_hit", "cache_hitpass", "cache_miss", "cache_hitmiss",
	"n_expired", "n_lru_nuked", "n_lru_moved", "n_lru_limited",
	"threads", "threads_limited", "threads_created", "threads_destroyed", "threads_failed", "thread_queue_len",
	"backend_conn", "backend_unhealthy", "backend_busy", "backend_fail",
	"backend_reuse", "backend_recycle", "backend_retry", "backend_req",
	"esi_errors", "esi_warnings", "uptime",
}

var mgtFields = []string{
	"uptime", "child_start", "child_exit", "child_stop", "child_died", "child_dump", "child_panic",
}

var backendFields = []string{"bereq_hdrbytes", "bereq_bodybytes", "beresp_hdrbytes", "beresp_bodybytes"}

var storageFields = []string{"g_space", "g_bytes", "g_alloc"}

// Snapshot measure sets can leave gaps for missing fields from the first poll.
// charts.yaml applies the rate and percentage algorithms to the raw totals.
type varnishMetrics struct {
	meter   metrix.SnapshotMeter
	main    metrix.SnapshotMeasureSetGauge
	mgt     metrix.SnapshotMeasureSetGauge
	backend metrix.SnapshotMeasureSetGauge
	storage metrix.SnapshotMeasureSetGauge
}

func newVarnishMetrics(store metrix.CollectorStore) varnishMetrics {
	meter := store.Write().SnapshotMeter("")
	group := func(name string, fields []string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}

	return varnishMetrics{
		meter:   meter,
		main:    group("main", mainFields),
		mgt:     group("mgt", mgtFields),
		backend: group("backend", backendFields),
		storage: group("storage", storageFields),
	}
}

func (m *varnishMetrics) observe(s *statistics) {
	m.main.ObserveFields(s.main)
	m.mgt.ObserveFields(s.mgt)
	for name, values := range s.backends {
		labels := m.meter.LabelSet(metrix.Label{
			Key:   "backend",
			Value: name,
		})
		m.backend.ObserveFields(values, labels)
	}
	for name, values := range s.storages {
		labels := m.meter.LabelSet(metrix.Label{
			Key:   "storage",
			Value: name,
		})
		m.storage.ObserveFields(values, labels)
	}
}
