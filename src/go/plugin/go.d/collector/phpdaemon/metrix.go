// SPDX-License-Identifier: GPL-3.0-or-later

package phpdaemon

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	alive       metrix.SnapshotGauge
	shutdown    metrix.SnapshotGauge
	idle        metrix.SnapshotGauge
	busy        metrix.SnapshotGauge
	reloading   metrix.SnapshotGauge
	preinit     metrix.SnapshotGauge
	init        metrix.SnapshotGauge
	initialized metrix.SnapshotGauge
	uptime      metrix.SnapshotMeasureSetGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		alive:       meter.Gauge("workers_alive"),
		shutdown:    meter.Gauge("workers_shutdown"),
		idle:        meter.Gauge("workers_idle"),
		busy:        meter.Gauge("workers_busy"),
		reloading:   meter.Gauge("workers_reloading"),
		preinit:     meter.Gauge("workers_preinit"),
		init:        meter.Gauge("workers_init"),
		initialized: meter.Gauge("workers_initialized"),
		uptime:      meter.MeasureSetGauge("uptime", metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{Name: "seconds"})),
	}
}

func (m *collectorMetrics) observe(st *fullStatus, hasUptime bool) {
	m.alive.Observe(float64(st.Alive))
	m.shutdown.Observe(float64(st.Shutdown))
	m.idle.Observe(float64(st.Idle))
	m.busy.Observe(float64(st.Busy))
	m.reloading.Observe(float64(st.Reloading))
	m.preinit.Observe(float64(st.Preinit))
	m.init.Observe(float64(st.Init))
	m.initialized.Observe(float64(st.Initialized))

	if hasUptime {
		// A measure set keeps the chart present with a gap even on the first poll after detection.
		seconds := math.NaN()
		if st.Uptime != nil {
			seconds = float64(*st.Uptime)
		}
		m.uptime.ObserveFields(map[string]metrix.SampleValue{"seconds": seconds})
	}
}
