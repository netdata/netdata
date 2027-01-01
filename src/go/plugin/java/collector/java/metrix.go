// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
)

type collectorMetrics struct {
	meter        metrix.SnapshotMeter
	http         metrix.SnapshotMeasureSetGauge
	unclassified metrix.SnapshotMeasureSetGauge
	active       metrix.SnapshotMeasureSetGauge
	latency      metrix.SnapshotMeasureSetGauge
	duration     metrix.SnapshotMeasureSetGauge
	pool         metrix.SnapshotMeasureSetGauge
	jvms         metrix.SnapshotMeasureSetGauge
	// durationFields counts the disjoint duration ranges, including the unbounded one.
	durationFields int
	// observed is keyed by JVM instance.
	observed map[string]*observedJVM
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	var ranges []string
	for _, bound := range ingest.DurationBounds() {
		ranges = append(ranges, "le_"+strconv.Itoa(int(bound*1000))+"ms")
	}
	ranges = append(ranges, "inf")
	return &collectorMetrics{
		meter:          meter,
		http:           meter.MeasureSetGauge("http", withFloatFields("requests", "client_errors", "server_errors")),
		unclassified:   meter.MeasureSetGauge("unclassified", withFloatFields("responses")),
		active:         meter.MeasureSetGauge("active", withFields("requests")),
		latency:        meter.MeasureSetGauge("latency", withFloatFields("average", "p95")),
		duration:       meter.MeasureSetGauge("duration", withFloatFields(ranges...), metrix.WithUnit("requests/s")),
		durationFields: len(ranges),
		pool: meter.MeasureSetGauge("hikari",
			withFields("active_connections", "idle_connections", "pending_requests", "limit")),
		jvms: meter.MeasureSetGauge("jvms",
			withFields("collecting", "no_data", "waiting", "refused", "not_loaded")),
		observed: make(map[string]*observedJVM),
	}
}

func withFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, 0, len(names))
	for _, name := range names {
		fields = append(fields, metrix.MeasureFieldSpec{Name: name})
	}
	return metrix.WithMeasureSetFields(fields...)
}

func withFloatFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, 0, len(names))
	for _, name := range names {
		fields = append(fields, metrix.MeasureFieldSpec{
			Name:  name,
			Float: true,
		})
	}
	return metrix.WithMeasureSetFields(fields...)
}
