// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"maps"
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

// Each writer returns the same fields for every response. Derive their schemas
// once so a new reading has only one definition in the collector.
var (
	systemFields = measureFields(systemValues(client.SystemStatistics{}))
	poolFields   = measureFields(poolValues(client.StoragePoolStatistics{}, client.StoragePool{}))
	sdcFields    = measureFields(sdcValues(client.SdcStatistics{}, client.Sdc{}))

	missingPool = missingValues(poolFields)
	missingSDC  = missingValues(sdcFields)
)

func measureFields(values map[string]metrix.SampleValue) []metrix.MeasureFieldSpec {
	fields := make([]metrix.MeasureFieldSpec, 0, len(values))
	for _, name := range slices.Sorted(maps.Keys(values)) {
		fields = append(fields, metrix.MeasureFieldSpec{
			Name: name,
		})
	}
	return fields
}

// Missing statistics must still materialize the charts, even on the first poll.
func missingValues(fields []metrix.MeasureFieldSpec) metrix.MeasureSetPoint {
	values := make([]metrix.SampleValue, len(fields))
	for i := range values {
		values[i] = math.NaN()
	}
	return metrix.MeasureSetPoint{
		Values: values,
	}
}

type poolMetrics struct {
	stats          metrix.SnapshotMeasureSetGauge
	high, critical metrix.SnapshotGauge
}

func newPoolMetrics(meter metrix.SnapshotMeter, prefix string) poolMetrics {
	return poolMetrics{
		stats:    meter.MeasureSetGauge(prefix, metrix.WithMeasureSetFields(poolFields...)),
		high:     meter.Gauge(prefix + "_capacity_alert_high_threshold"),
		critical: meter.Gauge(prefix + "_capacity_alert_critical_threshold"),
	}
}

// The system and pool dashboards calculate unused capacity from the health
// breakdown. The gateway's UnusedCapacityInKb is a different measurement.
func capacityValues(s client.CapacityStatistics) map[string]metrix.SampleValue {
	degraded := s.DegradedFailedCapacityInKb + s.DegradedHealthyCapacityInKb
	decreased := s.MaxCapacityInKb - s.CapacityLimitInKb
	used := s.ProtectedCapacityInKb + s.InMaintenanceCapacityInKb + decreased + degraded +
		s.FailedCapacityInKb + s.SpareCapacityInKb + s.UnreachableUnusedCapacityInKb + s.SnapCapacityInUseOccupiedInKb
	return map[string]metrix.SampleValue{
		"capacity_total":                           float64(s.MaxCapacityInKb),
		"capacity_thick_in_use":                    float64(s.ThickCapacityInUseInKb),
		"capacity_thin_in_use":                     float64(s.ThinCapacityInUseInKb),
		"capacity_snapshot":                        float64(s.SnapCapacityInUseOccupiedInKb),
		"capacity_spare":                           float64(s.SpareCapacityInKb),
		"capacity_decreased":                       float64(decreased),
		"capacity_unused":                          float64(s.MaxCapacityInKb - used),
		"capacity_in_use":                          float64(s.CapacityInUseInKb),
		"capacity_available_for_volume_allocation": float64(s.CapacityAvailableForVolumeAllocationInKb),
		"capacity_protected":                       float64(s.ProtectedCapacityInKb),
		"capacity_in_maintenance":                  float64(s.InMaintenanceCapacityInKb),
		"capacity_degraded":                        float64(degraded),
		"capacity_failed":                          float64(s.FailedCapacityInKb),
		"capacity_unreachable_unused":              float64(s.UnreachableUnusedCapacityInKb),
	}
}

// I/O charts display thousandths. Sum unscaled rates before truncation on the wire.
const ioPrecision = 1000

func bandwidth(b client.Bwc) float64 { return ratio(float64(b.TotalWeightInKb), float64(b.NumSeconds)) }
func iops(b client.Bwc) float64      { return ratio(float64(b.NumOccured), float64(b.NumSeconds)) }
func ioSize(b client.Bwc) float64    { return ratio(float64(b.TotalWeightInKb), float64(b.NumOccured)) }

func ratio(n, d float64) float64 {
	if d == 0 {
		return 0
	}
	return n / d
}
