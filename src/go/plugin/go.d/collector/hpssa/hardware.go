// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type hpssaController struct {
	model                   string
	slot                    string
	controllerStatus        string
	cacheBoardPresent       string
	cacheStatus             string
	batteryCapacitorStatus  string
	controllerTemperatureC  string
	cacheModuleTemperatureC string
	arrays                  map[string]*hpssaArray
	unassignedDrives        map[string]*hpssaPhysicalDrive

	info controllerInfo
}

type controllerInfo struct {
	labels              metrix.LabelSet
	hasTemperature      bool
	hasCache            bool
	hasCacheTemperature bool
	hasBattery          bool
}

type hpssaArray struct {
	id            string
	interfaceType string
	status        string
	arrayType     string
	logicalDrives map[string]*hpssaLogicalDrive

	labels metrix.LabelSet
}

type hpssaLogicalDrive struct {
	id             string
	status         string
	diskName       string
	driveType      string
	physicalDrives map[string]*hpssaPhysicalDrive

	labels metrix.LabelSet
}

type hpssaPhysicalDrive struct {
	location            string // port:box:bay
	status              string
	driveType           string
	interfaceType       string
	model               string
	currentTemperatureC string

	labels         metrix.LabelSet
	hasTemperature bool
}

// The first report (including Check) fixes labels and optional charts until the device disappears.
// Carry those properties forward through the hierarchy, never the previous readings.
func (m *metrics) trackController(ctrl, prev *hpssaController) {
	if prev == nil || prev.model != ctrl.model {
		prev = &hpssaController{}
		ctrl.info = controllerInfo{
			labels: m.meter.LabelSet(
				metrix.Label{
					Key:   "slot",
					Value: ctrl.slot,
				},
				metrix.Label{
					Key:   "model",
					Value: ctrl.model,
				},
			),
			hasTemperature:      ctrl.controllerTemperatureC != "",
			hasCache:            ctrl.cacheBoardPresent == "True",
			hasCacheTemperature: ctrl.cacheModuleTemperatureC != "",
			hasBattery:          ctrl.batteryCapacitorStatus != "",
		}
	} else {
		ctrl.info = prev.info
	}

	m.trackDrives(ctrl.slot, "na", "na", ctrl.unassignedDrives, prev.unassignedDrives)
	for id, array := range ctrl.arrays {
		m.trackArray(ctrl.slot, array, prev.arrays[id])
	}
}

func (m *metrics) trackArray(slot string, array, prev *hpssaArray) {
	if prev == nil {
		prev = &hpssaArray{}
		array.labels = m.meter.LabelSet(
			metrix.Label{
				Key:   "slot",
				Value: slot,
			},
			metrix.Label{
				Key:   "array_id",
				Value: array.id,
			},
			metrix.Label{
				Key:   "interface_type",
				Value: array.interfaceType,
			},
			metrix.Label{
				Key:   "array_type",
				Value: array.arrayType,
			},
		)
	} else {
		array.labels = prev.labels
	}

	for key, ld := range array.logicalDrives {
		old := prev.logicalDrives[key]
		if old == nil || old.id != ld.id {
			old = &hpssaLogicalDrive{}
			ld.labels = m.meter.LabelSet(
				metrix.Label{
					Key:   "slot",
					Value: slot,
				},
				metrix.Label{
					Key:   "array_id",
					Value: array.id,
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
		} else {
			ld.labels = old.labels
		}
		m.trackDrives(slot, array.id, ld.id, ld.physicalDrives, old.physicalDrives)
	}
}

func (m *metrics) trackDrives(slot, arrayID, logicalID string, drives, prev map[string]*hpssaPhysicalDrive) {
	for location, drive := range drives {
		if old := prev[location]; old != nil {
			drive.labels = old.labels
			drive.hasTemperature = old.hasTemperature
			continue
		}
		drive.hasTemperature = drive.currentTemperatureC != ""
		drive.labels = m.meter.LabelSet(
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
				Value: logicalID,
			},
			metrix.Label{
				Key:   "location",
				Value: location,
			},
			metrix.Label{
				Key:   "interface_type",
				Value: drive.interfaceType,
			},
			metrix.Label{
				Key:   "drive_type",
				Value: drive.driveType,
			},
			metrix.Label{
				Key:   "model",
				Value: drive.model,
			},
		)
	}
}
