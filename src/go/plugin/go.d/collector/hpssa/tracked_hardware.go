// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// controllerCharts holds the labels of a controller and which optional charts it has.
type controllerCharts struct {
	labels              metrix.LabelSet
	hasTemperature      bool
	hasCache            bool
	hasCacheTemperature bool
	hasBattery          bool
}

// physicalDriveCharts holds the labels of a physical drive and which optional charts it has.
type physicalDriveCharts struct {
	labels         metrix.LabelSet
	hasTemperature bool
}

// trackHardware gives each device the labels and optional charts of its first report. Later reports do not change them:
// a reading that ssacli stops reporting is a gap. A device missing from a report is forgotten and loses its charts.
func (c *Collector) trackHardware(controllers map[string]*controller) {
	for slot, ctrl := range controllers {
		c.trackController(ctrl, c.controllers[slot])
	}
	c.controllers = controllers
}

// The track functions take the same device in the previous report, or nil if it was not there.

func (c *Collector) trackController(ctrl, prev *controller) {
	if prev != nil && prev.model == ctrl.model {
		ctrl.charts = prev.charts
	} else {
		prev = &controller{}
		ctrl.charts = controllerCharts{
			labels:              c.metrics.controllerLabels(ctrl),
			hasTemperature:      ctrl.temperature != "",
			hasCache:            ctrl.hasCache(),
			hasCacheTemperature: ctrl.cacheTemperature != "",
			hasBattery:          ctrl.batteryStatus != "",
		}
	}
	for location, pd := range ctrl.unassignedDrives {
		c.trackPhysicalDrive(ctrl.slot, "na", "na", pd, prev.unassignedDrives[location])
	}
	for id, arr := range ctrl.arrays {
		c.trackArray(ctrl.slot, arr, prev.arrays[id])
	}
}

func (c *Collector) trackArray(slot string, arr, prev *array) {
	if prev != nil {
		arr.labels = prev.labels
	} else {
		prev = &array{}
		arr.labels = c.metrics.arrayLabels(slot, arr)
	}
	for key, ld := range arr.logicalDrives {
		c.trackLogicalDrive(slot, arr.id, ld, prev.logicalDrives[key])
	}
}

func (c *Collector) trackLogicalDrive(slot, arrayID string, ld, prev *logicalDrive) {
	if prev != nil && prev.id == ld.id {
		ld.labels = prev.labels
	} else {
		prev = &logicalDrive{}
		ld.labels = c.metrics.logicalDriveLabels(slot, arrayID, ld)
	}
	for location, pd := range ld.physicalDrives {
		c.trackPhysicalDrive(slot, arrayID, ld.id, pd, prev.physicalDrives[location])
	}
}

func (c *Collector) trackPhysicalDrive(slot, arrayID, logicalDriveID string, pd, prev *physicalDrive) {
	if prev != nil {
		pd.charts = prev.charts
		return
	}
	pd.charts = physicalDriveCharts{
		labels:         c.metrics.physicalDriveLabels(slot, arrayID, logicalDriveID, pd),
		hasTemperature: pd.temperature != "",
	}
}
