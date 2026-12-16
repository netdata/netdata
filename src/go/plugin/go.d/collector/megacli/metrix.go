// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Only snapshot MeasureSet gauges can publish a gap for a reading lost
// between Check and the first Collect. The drive charts apply incremental
// to the raw totals in charts.yaml.
type metrics struct {
	meter       metrix.SnapshotMeter
	health      metrix.SnapshotMeasureSetGauge
	errors      metrix.SnapshotMeasureSetGauge
	battery     metrix.SnapshotMeasureSetGauge
	degradation metrix.SnapshotMeasureSetGauge

	adapters map[string]*deviceCharts
	drives   map[string]*deviceCharts
	bbus     map[string]*deviceCharts
	capacity map[string]*deviceCharts
}

var adapterStates = [...]string{"optimal", "degraded", "partially_degraded", "failed"}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	states := make([]metrix.MeasureFieldSpec, len(adapterStates))
	for i, state := range adapterStates {
		states[i].Name = state
	}
	return metrics{
		meter:  meter,
		health: meter.MeasureSetGauge("adapter_health", metrix.WithMeasureSetFields(states...)),
		errors: meter.MeasureSetGauge("phys_drive", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{Name: "media_errors"},
			metrix.MeasureFieldSpec{Name: "predictive_failures"},
		)),
		battery: meter.MeasureSetGauge("bbu", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{Name: "charge"},
			metrix.MeasureFieldSpec{Name: "recharge_cycles"},
			metrix.MeasureFieldSpec{Name: "temperature"},
		)),
		degradation: meter.MeasureSetGauge("bbu_capacity", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{Name: "degradation"},
		)),
		adapters: make(map[string]*deviceCharts),
		drives:   make(map[string]*deviceCharts),
		bbus:     make(map[string]*deviceCharts),
		capacity: make(map[string]*deviceCharts),
	}
}

func (m *metrics) reset() {
	for _, devices := range []map[string]*deviceCharts{m.adapters, m.drives, m.bbus, m.capacity} {
		for _, ch := range devices {
			for i := range ch.values {
				ch.values[i] = math.NaN()
			}
		}
	}
}

func (m *metrics) write() {
	write := func(gauge metrix.SnapshotMeasureSetGauge, devices map[string]*deviceCharts) {
		for _, ch := range devices {
			gauge.ObservePoint(metrix.MeasureSetPoint{Values: ch.values}, ch.labels)
		}
	}
	write(m.health, m.adapters)
	write(m.errors, m.drives)
	write(m.battery, m.bbus)
	write(m.degradation, m.capacity)
}
