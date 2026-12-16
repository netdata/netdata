// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// Even a whole device can be missing on the first poll after Check. Snapshot
// MeasureSet gauges can define its charts with gaps in every field, including
// statuses and counters. The drive totals use incremental charts in charts.yaml.
type collectorMetrics struct {
	meter            metrix.SnapshotMeter
	health           metrix.SnapshotMeasureSetGauge
	megaRAID         metrix.SnapshotMeasureSetGauge
	roc              metrix.SnapshotMeasureSetGauge
	bbu              metrix.SnapshotMeasureSetGauge
	drive            metrix.SnapshotMeasureSetGauge
	driveTemperature metrix.SnapshotMeasureSetGauge
}

var megaRAIDFields = [...]metrix.MeasureFieldSpec{
	{Name: "optimal"},
	{Name: "degraded"},
	{Name: "partially_degraded"},
	{Name: "failed"},
	{Name: "bbu_healthy"},
	{Name: "bbu_unhealthy"},
	{Name: "bbu_na"},
}

var driveFields = [...]metrix.MeasureFieldSpec{
	{Name: "media_errors"},
	{Name: "other_errors"},
	{Name: "predictive_failures"},
	{Name: "smart_active"},
	{Name: "smart_inactive"},
}

func newMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	temperature := metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{
		Name: "temperature",
	})
	health := metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{
			Name: "healthy",
		},
		metrix.MeasureFieldSpec{
			Name: "unhealthy",
		},
	)
	return collectorMetrics{
		meter:            meter,
		health:           meter.MeasureSetGauge("controller_health", health),
		megaRAID:         meter.MeasureSetGauge("controller", metrix.WithMeasureSetFields(megaRAIDFields[:]...)),
		roc:              meter.MeasureSetGauge("controller_roc", temperature),
		bbu:              meter.MeasureSetGauge("bbu", temperature),
		drive:            meter.MeasureSetGauge("drive", metrix.WithMeasureSetFields(driveFields[:]...)),
		driveTemperature: meter.MeasureSetGauge("physical_drive", temperature),
	}
}
