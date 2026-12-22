// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import (
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) write(controllers map[string]*controller) {
	for _, ctrl := range controllers {
		m.writeController(ctrl)
		m.writeCache(ctrl)
		m.writePhysicalDrives(ctrl.unassignedDrives)
		for _, arr := range ctrl.arrays {
			m.arrayStatus.ObserveStateSet(statusPoint(arr.status), arr.labels)
			for _, ld := range arr.logicalDrives {
				m.logicalDriveStatus.ObserveStateSet(statusPoint(ld.status), ld.labels)
				m.writePhysicalDrives(ld.physicalDrives)
			}
		}
	}
}

func (m *metrics) writeController(ctrl *controller) {
	m.controllerStatus.ObserveStateSet(statusPoint(ctrl.status), ctrl.charts.labels)
	if ctrl.charts.hasTemperature {
		observeTemperature(m.controllerTemperature, ctrl.temperature, ctrl.charts.labels)
	}
}

// writeCache leaves gaps in the charts of a cache module that is no longer present.
func (m *metrics) writeCache(ctrl *controller) {
	charts, present := ctrl.charts, ctrl.hasCache()
	m.cachePresence.ObserveStateSet(metrix.StateSetPoint{
		States: map[string]bool{
			"present":     present,
			"not_present": !present,
		},
	}, charts.labels)
	if !charts.hasCache {
		return
	}

	observeCacheStatus(m.cacheStatus, present, ctrl.cacheStatus, charts.labels)
	if charts.hasBattery {
		observeCacheStatus(m.batteryStatus, present, ctrl.batteryStatus, charts.labels)
	}
	if charts.hasCacheTemperature {
		temperature := ctrl.cacheTemperature
		if !present {
			temperature = ""
		}
		observeTemperature(m.cacheTemperature, temperature, charts.labels)
	}
}

func (m *metrics) writePhysicalDrives(drives map[string]*physicalDrive) {
	for _, pd := range drives {
		m.physicalDriveStatus.ObserveStateSet(statusPoint(pd.status), pd.charts.labels)
		if pd.charts.hasTemperature {
			observeTemperature(m.physicalDriveTemperature, pd.temperature, pd.charts.labels)
		}
	}
}

func statusPoint(status string) metrix.StateSetPoint {
	ok, nok := parseStatus(status)
	return metrix.StateSetPoint{
		States: map[string]bool{
			"ok":  ok,
			"nok": nok,
		},
	}
}

// observeCacheStatus writes the status of the cache module or its battery, or a gap if there is no cache module.
func observeCacheStatus(gauge metrix.SnapshotMeasureSetGauge, present bool, status string, labels metrix.LabelSet) {
	values := map[string]metrix.SampleValue{"ok": math.NaN(), "nok": math.NaN()}
	if present {
		ok, nok := parseStatus(status)
		values["ok"], values["nok"] = boolValue(ok), boolValue(nok)
	}
	gauge.ObserveFields(values, labels)
}

// parseStatus treats any status other than "OK" as a problem. Neither is true if ssacli reported no status.
func parseStatus(status string) (ok, nok bool) {
	return status == "OK", status != "" && status != "OK"
}

func boolValue(b bool) metrix.SampleValue {
	if b {
		return 1
	}
	return 0
}

// observeTemperature writes whole degrees Celsius, or a gap if ssacli did not report a number.
func observeTemperature(gauge metrix.SnapshotMeasureSetGauge, temperature string, labels metrix.LabelSet) {
	value, err := strconv.ParseFloat(temperature, 64)
	if err != nil || math.IsInf(value, 0) {
		value = math.NaN()
	}
	gauge.ObserveFields(map[string]metrix.SampleValue{
		"temperature": math.Trunc(value),
	}, labels)
}
