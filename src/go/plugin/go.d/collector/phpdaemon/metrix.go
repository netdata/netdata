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

func (m *collectorMetrics) observe(status *fullStatus, hasUptime bool) {
	m.alive.Observe(float64(status.Alive))
	m.shutdown.Observe(float64(status.Shutdown))
	m.idle.Observe(float64(*status.Idle))
	m.busy.Observe(float64(*status.Busy))
	m.reloading.Observe(float64(status.Reloading))
	m.preinit.Observe(float64(status.Preinit))
	m.init.Observe(float64(status.Init))
	m.initialized.Observe(float64(*status.Idle - status.Preinit - status.Init))

	if hasUptime {
		m.observeUptime(status.Uptime)
	}
}

// observeUptime keeps the uptime chart with a gap when the response has no uptime.
func (m *collectorMetrics) observeUptime(uptime *int64) {
	seconds := math.NaN()
	if uptime != nil {
		seconds = float64(*uptime)
	}
	m.uptime.ObserveFields(map[string]metrix.SampleValue{"seconds": seconds})
}
