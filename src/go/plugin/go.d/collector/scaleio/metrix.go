// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"maps"
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

// collectorMetrics holds the instruments. Each charted pool and SDC has its own, by instance ID.
type collectorMetrics struct {
	meter  metrix.SnapshotMeter
	system metrix.SnapshotMeasureSetGauge
	pools  map[string]poolMetrics
	sdcs   map[string]metrix.SnapshotMeasureSetGauge
}

type poolMetrics struct {
	stats             metrix.SnapshotMeasureSetGauge
	highThreshold     metrix.SnapshotGauge
	criticalThreshold metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		meter:  meter,
		system: meter.MeasureSetGauge("system", metrix.WithMeasureSetFields(systemFields...)),
		pools:  make(map[string]poolMetrics),
		sdcs:   make(map[string]metrix.SnapshotMeasureSetGauge),
	}
}

func newPoolMetrics(meter metrix.SnapshotMeter, prefix string) poolMetrics {
	return poolMetrics{
		stats:             meter.MeasureSetGauge(prefix, metrix.WithMeasureSetFields(poolFields...)),
		highThreshold:     meter.Gauge(prefix + "_capacity_alert_high_threshold"),
		criticalThreshold: meter.Gauge(prefix + "_capacity_alert_critical_threshold"),
	}
}

func newSDCGauge(meter metrix.SnapshotMeter, prefix string) metrix.SnapshotMeasureSetGauge {
	return meter.MeasureSetGauge(prefix, metrix.WithMeasureSetFields(sdcFields...))
}

// The functions in write_metrics.go set the same fields for every response, so they also define the fields of the
// instruments.
var (
	systemFields = fieldSpecs(systemValues(client.SystemStatistics{}))
	poolFields   = fieldSpecs(poolValues(client.StoragePoolStatistics{}, client.StoragePool{}))
	sdcFields    = fieldSpecs(sdcValues(client.SDCStatistics{}, client.SDC{}))

	poolGap = gapPoint(poolFields)
	sdcGap  = gapPoint(sdcFields)
)

func fieldSpecs(values fieldValues) []metrix.MeasureFieldSpec {
	specs := make([]metrix.MeasureFieldSpec, 0, len(values))
	for _, name := range slices.Sorted(maps.Keys(values)) {
		specs = append(specs, metrix.MeasureFieldSpec{
			Name: name,
		})
	}
	return specs
}

// gapPoint returns a point without values. It keeps the charts of an instance that reports nothing.
func gapPoint(fields []metrix.MeasureFieldSpec) metrix.MeasureSetPoint {
	return metrix.MeasureSetPoint{
		Values: slices.Repeat([]metrix.SampleValue{math.NaN()}, len(fields)),
	}
}
