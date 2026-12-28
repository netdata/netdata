// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
)

type collectorMetrics struct {
	meter    metrix.SnapshotMeter
	jvms     metrix.SnapshotMeasureSetGauge
	http     metrix.SnapshotMeasureSetGauge
	duration metrix.SnapshotMeasureSetGauge
	pool     metrix.SnapshotMeasureSetGauge
	// durationFields counts the disjoint duration ranges, including the unbounded one.
	durationFields int
	// observed is keyed by JVM instance.
	observed map[string]*observedSignals
}

// forget ends the charts of JVMs that are not monitored anymore.
func (m *collectorMetrics) forget(instances []string) {
	for _, instance := range instances {
		delete(m.observed, instance)
	}
}

// observedSignals remembers which charts of a JVM exist, never previously
// collected values.
type observedSignals struct {
	application string
	http        bool
	duration    bool
	poolIDs     []string
	// exportsWithoutPools counts successive HTTP exports that carried no pool.
	exportsWithoutPools int
	retiredPoolIDs      []string
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	var ranges []string
	for _, bound := range ingest.DurationBounds() {
		ranges = append(ranges, "le_"+strconv.Itoa(int(bound*1000))+"ms")
	}
	ranges = append(ranges, "inf")
	return &collectorMetrics{
		meter: meter,
		jvms: meter.MeasureSetGauge("jvms",
			withFields("collecting", "no_data", "waiting", "refused", "not_loaded")),
		http: meter.MeasureSetGauge(
			"http",
			withFields("requests", "server_errors", "unclassified_responses"),
		),
		duration:       meter.MeasureSetGauge("duration", withFields(ranges...), metrix.WithUnit("requests/s")),
		durationFields: len(ranges),
		pool: meter.MeasureSetGauge("hikari",
			withFields("active_connections", "idle_connections", "pending_requests", "limit")),
		observed: make(map[string]*observedSignals),
	}
}

func withFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, 0, len(names))
	for _, name := range names {
		fields = append(fields, metrix.MeasureFieldSpec{Name: name})
	}
	return metrix.WithMeasureSetFields(fields...)
}
