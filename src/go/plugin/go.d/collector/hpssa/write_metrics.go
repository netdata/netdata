// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import (
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) write(controllers map[string]*hpssaController) {
	for _, ctrl := range controllers {
		m.writeController(ctrl)
		m.writeDrives(ctrl.unassignedDrives)
		for _, array := range ctrl.arrays {
			m.arrayStatus.ObserveStateSet(statusPoint(array.status), array.labels)
			for _, ld := range array.logicalDrives {
				m.logicalDriveStatus.ObserveStateSet(statusPoint(ld.status), ld.labels)
				m.writeDrives(ld.physicalDrives)
			}
		}
	}
}

func (m *metrics) writeController(ctrl *hpssaController) {
	info := ctrl.info
	m.controllerStatus.ObserveStateSet(statusPoint(ctrl.controllerStatus), info.labels)
	if info.hasTemperature {
		observeTemperature(m.controllerTemperature, info.labels, ctrl.controllerTemperatureC)
	}

	present := ctrl.cacheBoardPresent == "True"
	m.cachePresence.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{
			"present":     present,
			"not_present": !present,
		},
	}, info.labels)
	if !info.hasCache {
		return
	}

	observeCacheStatus(m.cacheStatus, info.labels, present, ctrl.cacheStatus)
	if info.hasCacheTemperature {
		temp := ctrl.cacheModuleTemperatureC
		if !present {
			temp = ""
		}
		observeTemperature(m.cacheTemperature, info.labels, temp)
	}
	if info.hasBattery {
		observeCacheStatus(m.batteryStatus, info.labels, present, ctrl.batteryCapacitorStatus)
	}
}

func (m *metrics) writeDrives(drives map[string]*hpssaPhysicalDrive) {
	for _, drive := range drives {
		m.physicalDriveStatus.ObserveStateSet(statusPoint(drive.status), drive.labels)
		if drive.hasTemperature {
			observeTemperature(m.driveTemperature, drive.labels, drive.currentTemperatureC)
		}
	}
}

func statusPoint(status string) metrix.StateSetPoint {
	return metrix.StateSetPoint{
		States: map[string]bool{
			"ok":  status == "OK",
			"nok": status != "" && status != "OK",
		},
	}
}

// An absent cache leaves gaps in both states. A present cache with no status reports two zeros.
func observeCacheStatus(gauge metrix.SnapshotMeasureSetGauge, labels metrix.LabelSet, present bool, status string) {
	var ok, nok float64
	switch {
	case !present:
		ok, nok = math.NaN(), math.NaN()
	case status == "OK":
		ok = 1
	case status != "":
		nok = 1
	}
	gauge.ObserveFields(map[string]metrix.SampleValue{"ok": ok, "nok": nok}, labels)
}

func observeTemperature(gauge metrix.SnapshotMeasureSetGauge, labels metrix.LabelSet, raw string) {
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsInf(value, 0) {
		value = math.NaN()
	}
	gauge.ObserveFields(map[string]metrix.SampleValue{"temperature": math.Trunc(value)}, labels)
}
