// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// raidMetrics writes snapshot MeasureSet gauges, the instrument that can record an unavailable
// reading. The drive counts are totals: charts.yaml turns them into rates.
type raidMetrics struct {
	meter         metrix.SnapshotMeter
	adapterHealth metrix.SnapshotMeasureSetGauge
	driveErrors   metrix.SnapshotMeasureSetGauge
	bbu           metrix.SnapshotMeasureSetGauge
	bbuCapacity   metrix.SnapshotMeasureSetGauge
}

func newRAIDMetrics(store metrix.CollectorStore) raidMetrics {
	meter := store.Write().SnapshotMeter("")
	return raidMetrics{
		meter: meter,
		adapterHealth: meter.MeasureSetGauge("adapter_health", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "optimal",
			},
			metrix.MeasureFieldSpec{
				Name: "degraded",
			},
			metrix.MeasureFieldSpec{
				Name: "partially_degraded",
			},
			metrix.MeasureFieldSpec{
				Name: "failed",
			},
		)),
		driveErrors: meter.MeasureSetGauge("phys_drive", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "media_errors",
			},
			metrix.MeasureFieldSpec{
				Name: "predictive_failures",
			},
		)),
		bbu: meter.MeasureSetGauge("bbu", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "charge",
			},
			metrix.MeasureFieldSpec{
				Name: "recharge_cycles",
			},
			metrix.MeasureFieldSpec{
				Name: "temperature",
			},
		)),
		bbuCapacity: meter.MeasureSetGauge("bbu_capacity", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "degradation",
			},
		)),
	}
}

func (m *raidMetrics) adapterLabels(number string) metrix.LabelSet {
	return m.meter.LabelSet(metrix.Label{
		Key:   "adapter_number",
		Value: number,
	})
}

// driveLabels gives a drive either the wwn or the enclosure_number label: it decides which of the
// two charts of each drive context in charts.yaml the drive gets.
func (m *raidMetrics) driveLabels(drive driveInfo) metrix.LabelSet {
	identity := metrix.Label{
		Key:   "wwn",
		Value: drive.wwn,
	}
	if drive.wwn == "" {
		identity = metrix.Label{
			Key:   "enclosure_number",
			Value: drive.enclosureNumber,
		}
	}
	return m.meter.LabelSet(
		identity,
		metrix.Label{
			Key:   "adapter_number",
			Value: drive.adapterNumber,
		},
		metrix.Label{
			Key:   "slot_number",
			Value: drive.slotNumber,
		},
		metrix.Label{
			Key:   "drive_position",
			Value: drive.position,
		},
		metrix.Label{
			Key:   "drive_type",
			Value: drive.driveType,
		},
	)
}

func (m *raidMetrics) bbuLabels(adapterNumber string, bbu bbuInfo) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "adapter_number",
			Value: adapterNumber,
		},
		metrix.Label{
			Key:   "battery_type",
			Value: bbu.batteryType,
		},
	)
}
