// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// The fields the charts show, as varnishstat names them after the group (MAIN.sess_conn is sess_conn).
var (
	mainFields = []string{
		"sess_conn", "sess_dropped", "client_req",
		"cache_hit", "cache_hitpass", "cache_miss", "cache_hitmiss",
		"n_expired", "n_lru_nuked", "n_lru_moved",
		"threads", "threads_limited", "threads_created", "threads_destroyed", "threads_failed", "thread_queue_len",
		"backend_conn", "backend_unhealthy", "backend_busy", "backend_fail",
		"backend_reuse", "backend_recycle", "backend_retry", "backend_req",
		"esi_errors", "esi_warnings", "uptime",
	}
	mgtFields = []string{
		"uptime",
		"child_start", "child_exit", "child_stop", "child_died", "child_dump", "child_panic",
	}
	backendFields = []string{"bereq_hdrbytes", "bereq_bodybytes", "beresp_hdrbytes", "beresp_bodybytes"}
	storageFields = []string{"g_space", "g_bytes", "g_alloc"}
)

// varnishMetrics stores each report in gauge measure sets, which keep a field the report does not have as a gap, also
// in the first report. Counters are stored as varnishstat reports them; charts.yaml computes rates and percentages.
type varnishMetrics struct {
	meter   metrix.SnapshotMeter
	main    metrix.SnapshotMeasureSetGauge
	mgt     metrix.SnapshotMeasureSetGauge
	backend metrix.SnapshotMeasureSetGauge
	storage metrix.SnapshotMeasureSetGauge
}

func newVarnishMetrics(store metrix.CollectorStore) varnishMetrics {
	meter := store.Write().SnapshotMeter("")
	measureSet := func(name string, fields []string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}

	return varnishMetrics{
		meter:   meter,
		main:    measureSet("main", mainFields),
		mgt:     measureSet("mgt", mgtFields),
		backend: measureSet("backend", backendFields),
		storage: measureSet("storage", storageFields),
	}
}

func (m *varnishMetrics) write(s *stats) {
	m.main.ObserveFields(s.main)
	m.mgt.ObserveFields(s.mgt)
	for backend, values := range s.backends {
		m.backend.ObserveFields(values, m.meter.LabelSet(metrix.Label{
			Key:   "backend",
			Value: backend,
		}))
	}
	for storage, values := range s.storages {
		m.storage.ObserveFields(values, m.meter.LabelSet(metrix.Label{
			Key:   "storage",
			Value: storage,
		}))
	}
}
