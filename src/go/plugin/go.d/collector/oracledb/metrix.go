// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"maps"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Only snapshot gauge fields can represent a missing reading on the first poll.
// Cumulative fields use the incremental algorithm in charts.yaml.
type metrics struct {
	spaceLabels map[string]tablespaceLabels
	meter       metrix.SnapshotMeter
	sysMetrics  metrix.SnapshotMeasureSetGauge
	sysStat     metrix.SnapshotMeasureSetGauge
	tablespace  metrix.SnapshotMeasureSetGauge
	waitClass   metrix.SnapshotMeasureSetGaugeVec
}

type tablespaceLabels struct {
	autoextend string
	set        metrix.LabelSet
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		spaceLabels: make(map[string]tablespaceLabels),
		meter:       meter,
		sysMetrics:  meter.MeasureSetGauge("sysmetric", measureFields(slices.Sorted(maps.Values(sysMetricFields))...)),
		sysStat:     meter.MeasureSetGauge("sysstat", measureFields(slices.Sorted(maps.Values(sysStatFields))...)),
		tablespace:  meter.MeasureSetGauge("tablespace", measureFields("utilization", "avail", "used")),
		waitClass:   meter.Vec("wait_class").MeasureSetGauge("wait_class", measureFields("wait_time")),
	}
}

func measureFields(names ...string) metrix.InstrumentOption {
	specs := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		specs[i].Name = name
	}
	return metrix.WithMeasureSetFields(specs...)
}
