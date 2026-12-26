// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/ingest"
)

type instruments struct {
	meter                metrix.SnapshotMeter
	http, duration, pool metrix.SnapshotMeasureSetGauge
	bucketCount          int
	observed             map[string]*observedSignals
}

// Remember only the chart identities, never previously collected values.
type observedSignals struct {
	application    string
	http, duration bool
	poolIDs        []string
	httpOnly       int
	retiredPools   []string
}

func newInstruments(store metrix.CollectorStore) instruments {
	m := store.Write().SnapshotMeter("")
	var buckets []metrix.MeasureFieldSpec
	for _, bound := range ingest.DurationBounds() {
		buckets = append(buckets, metrix.MeasureFieldSpec{Name: "le_" + strconv.Itoa(int(bound*1000)) + "ms"})
	}
	buckets = append(buckets, metrix.MeasureFieldSpec{Name: "inf"})
	return instruments{
		meter:       m,
		observed:    make(map[string]*observedSignals),
		bucketCount: len(buckets),
		http: m.MeasureSetGauge("http", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{Name: "requests"},
			metrix.MeasureFieldSpec{Name: "server_errors"},
			metrix.MeasureFieldSpec{Name: "unclassified_responses"},
		)),
		duration: m.MeasureSetGauge("duration", metrix.WithMeasureSetFields(buckets...), metrix.WithUnit("requests/s")),
		pool: m.MeasureSetGauge("hikari", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{Name: "active_connections"},
			metrix.MeasureFieldSpec{Name: "idle_connections"},
			metrix.MeasureFieldSpec{Name: "pending_requests"},
			metrix.MeasureFieldSpec{Name: "limit"},
		)),
	}
}
