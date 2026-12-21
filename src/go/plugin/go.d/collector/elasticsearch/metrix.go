// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"maps"
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metrics struct {
	meter                         metrix.SnapshotMeter
	nodes, health, stats, indices readings
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		meter:   meter,
		nodes:   newReadings(meter, "node", nodeFields(&esNodeStats{})),
		health:  newReadings(meter, "cluster_health", clusterHealthFields(&esClusterHealth{})),
		stats:   newReadings(meter, "cluster_stats", clusterStatsFields(&esClusterStats{})),
		indices: newReadings(meter, "index", indexFields(&esIndexStats{})),
	}
}

// readings is a snapshot measure set gauge: the only instrument that can keep every chart of a failed request with
// gaps. The chart template marks the cumulative fields as incremental.
type readings struct {
	metrix.SnapshotMeasureSetGauge
	gap metrix.MeasureSetPoint
}

// newReadings declares the fields of a write map, which ObserveFields then requires exactly.
func newReadings(meter metrix.SnapshotMeter, name string, fields map[string]metrix.SampleValue) readings {
	specs := make([]metrix.MeasureFieldSpec, 0, len(fields))
	gap := make([]metrix.SampleValue, 0, len(fields))
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		specs = append(specs, metrix.MeasureFieldSpec{
			Name: field,
		})
		gap = append(gap, math.NaN())
	}
	return readings{
		SnapshotMeasureSetGauge: meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...)),
		gap: metrix.MeasureSetPoint{
			Values: gap,
		},
	}
}

func (r readings) observeGap(labels metrix.LabelSet) {
	r.ObservePoint(r.gap, labels)
}
