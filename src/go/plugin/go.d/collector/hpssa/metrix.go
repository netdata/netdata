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

	// These charts can have gaps while their device is still present.
	controllerTemperature metrix.SnapshotMeasureSetGauge
	cacheStatus           metrix.SnapshotMeasureSetGauge
	cacheTemperature      metrix.SnapshotMeasureSetGauge
	batteryStatus         metrix.SnapshotMeasureSetGauge
	driveTemperature      metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")

	status := func(name string) metrix.StateSetInstrument {
		// An empty status leaves both states off.
		return meter.StateSet(name, metrix.WithStateSetStates("ok", "nok"), metrix.WithStateSetMode(metrix.ModeBitSet))
	}
	cacheStatus := func(name string) metrix.SnapshotMeasureSetGauge {
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "ok",
			},
			metrix.MeasureFieldSpec{
				Name: "nok",
			},
		))
	}
	temperature := func(name string) metrix.SnapshotMeasureSetGauge {
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{
			Name: "temperature",
		}))
	}

	return metrics{
		meter:                 meter,
		controllerStatus:      status("controller_status"),
		controllerTemperature: temperature("controller"),
		cachePresence: meter.StateSet("cache_presence_status",
			metrix.WithStateSetStates("present", "not_present"), metrix.WithStateSetMode(metrix.ModeEnum)),
		cacheStatus:         cacheStatus("cache_status"),
		cacheTemperature:    temperature("cache"),
		batteryStatus:       cacheStatus("cache_battery_status"),
		arrayStatus:         status("array_status"),
		logicalDriveStatus:  status("logical_drive_status"),
		physicalDriveStatus: status("physical_drive_status"),
		driveTemperature:    temperature("physical_drive"),
	}
}
