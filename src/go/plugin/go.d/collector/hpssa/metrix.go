// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type metrics struct {
	meter metrix.SnapshotMeter

	controllerStatus    metrix.StateSetInstrument
	cachePresence       metrix.StateSetInstrument
	arrayStatus         metrix.StateSetInstrument
	logicalDriveStatus  metrix.StateSetInstrument
	physicalDriveStatus metrix.StateSetInstrument

	// Readings that can be unavailable while the device is present. A StateSet cannot record that, so the status of the
	// cache and the battery are gauges too.
	controllerTemperature    metrix.SnapshotMeasureSetGauge
	cacheStatus              metrix.SnapshotMeasureSetGauge
	cacheTemperature         metrix.SnapshotMeasureSetGauge
	batteryStatus            metrix.SnapshotMeasureSetGauge
	physicalDriveTemperature metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")

	// Both states are off if ssacli reports no status.
	status := func(name string) metrix.StateSetInstrument {
		return meter.StateSet(name, metrix.WithStateSetStates("ok", "nok"), metrix.WithStateSetMode(metrix.ModeBitSet))
	}
	// The name of a gauge in charts.yaml is <name>_<field>.
	gauge := func(name string, fields ...string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}

	return metrics{
		meter: meter,

		controllerStatus: status("controller_status"),
		cachePresence: meter.StateSet("cache_presence_status",
			metrix.WithStateSetStates("present", "not_present"), metrix.WithStateSetMode(metrix.ModeEnum)),
		arrayStatus:         status("array_status"),
		logicalDriveStatus:  status("logical_drive_status"),
		physicalDriveStatus: status("physical_drive_status"),

		controllerTemperature:    gauge("controller", "temperature"),
		cacheStatus:              gauge("cache_status", "ok", "nok"),
		cacheTemperature:         gauge("cache", "temperature"),
		batteryStatus:            gauge("cache_battery_status", "ok", "nok"),
		physicalDriveTemperature: gauge("physical_drive", "temperature"),
	}
}

func (m *metrics) controllerLabels(ctrl *controller) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "slot",
			Value: ctrl.slot,
		},
		metrix.Label{
			Key:   "model",
			Value: ctrl.model,
		},
	)
}

func (m *metrics) arrayLabels(slot string, arr *array) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "slot",
			Value: slot,
		},
		metrix.Label{
			Key:   "array_id",
			Value: arr.id,
		},
		metrix.Label{
			Key:   "interface_type",
			Value: arr.interfaceType,
		},
		metrix.Label{
			Key:   "array_type",
			Value: arr.arrayType,
		},
	)
}

func (m *metrics) logicalDriveLabels(slot, arrayID string, ld *logicalDrive) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "slot",
			Value: slot,
		},
		metrix.Label{
			Key:   "array_id",
			Value: arrayID,
		},
		metrix.Label{
			Key:   "logical_drive_id",
			Value: ld.id,
		},
		metrix.Label{
			Key:   "disk_name",
			Value: ld.diskName,
		},
		metrix.Label{
			Key:   "drive_type",
			Value: ld.driveType,
		},
	)
}

func (m *metrics) physicalDriveLabels(slot, arrayID, logicalDriveID string, pd *physicalDrive) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "slot",
			Value: slot,
		},
		metrix.Label{
			Key:   "array_id",
			Value: arrayID,
		},
		metrix.Label{
			Key:   "logical_drive_id",
			Value: logicalDriveID,
		},
		metrix.Label{
			Key:   "location",
			Value: pd.location,
		},
		metrix.Label{
			Key:   "interface_type",
			Value: pd.interfaceType,
		},
		metrix.Label{
			Key:   "drive_type",
			Value: pd.driveType,
		},
		metrix.Label{
			Key:   "model",
			Value: pd.model,
		},
	)
}
