// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"math"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writeMetrics writes the readings of all tracked hardware, with gaps for what the report lacks.
func (c *Collector) writeMetrics(report *raidReport) {
	for number, tracked := range c.hardware.controllers {
		c.metrics.writeController(tracked, report.driver, report.controllers[number])
	}
	for _, tracked := range c.hardware.drives {
		c.metrics.writeDrive(tracked, report.drives[tracked.id])
	}
}

// The writers take nil for a controller or a drive that has no readings in this poll.

func (m *raidMetrics) writeController(tracked *trackedController, reportDriver string, controller *controllerInfo) {
	m.writeControllerHealth(tracked.labels, reportDriver, controller)

	// The driver of the report decides how it is read. A controller with the other driver has only its health.
	if tracked.driver != reportDriver {
		controller = nil
	}
	switch tracked.driver {
	case driverMegaRAID:
		m.writeControllerStatus(tracked.labels, controller)
		m.writeBBUStatus(tracked.labels, controller)
		for bbuNumber, labels := range tracked.bbus {
			m.writeBBUTemperature(labels, controller, bbuNumber)
		}
	case driverSAS:
		if tracked.hasROCSensor {
			m.writeROCTemperature(tracked.labels, controller)
		}
	}
}

func (m *raidMetrics) writeControllerHealth(labels metrix.LabelSet, reportDriver string, controller *controllerInfo) {
	var health string
	if controller != nil {
		healthyStatus := "optimal"
		if reportDriver == driverSAS {
			healthyStatus = "ok"
		}
		health = "unhealthy"
		if strings.EqualFold(controller.Status.Controller, healthyStatus) {
			health = "healthy"
		}
	}
	m.controllerHealth.ObserveFields(activeState(controller != nil, health, controllerHealthStates), labels)
}

// writeControllerStatus leaves all states at zero for a status that is not one of them, such as "Needs Attention".
func (m *raidMetrics) writeControllerStatus(labels metrix.LabelSet, controller *controllerInfo) {
	var status string
	if controller != nil {
		status = strings.ToLower(controller.Status.Controller)
	}
	m.controllerStatus.ObserveFields(activeState(controller != nil, status, controllerStates), labels)
}

func (m *raidMetrics) writeBBUStatus(labels metrix.LabelSet, controller *controllerInfo) {
	var state string
	if controller != nil {
		state = controller.bbuState()
	}
	m.bbuStatus.ObserveFields(activeState(state != "", state, bbuStates), labels)
}

func (m *raidMetrics) writeROCTemperature(labels metrix.LabelSet, controller *controllerInfo) {
	temperature := math.NaN()
	if controller != nil && controller.hasROCSensor() {
		temperature = float64(controller.Hardware.ROCTemperature)
	}
	observeTemperature(m.roc, labels, temperature)
}

func (m *raidMetrics) writeBBUTemperature(labels metrix.LabelSet, controller *controllerInfo, bbuNumber int) {
	temperature := math.NaN()
	if controller != nil && bbuNumber < len(controller.BBUs) {
		temperature = parseTemperature(controller.BBUs[bbuNumber].Temperature)
	}
	observeTemperature(m.bbu, labels, temperature)
}

func (m *raidMetrics) writeDrive(tracked trackedDrive, drive *driveInfo) {
	var state driveState
	var smartAlert string
	if drive != nil {
		state = drive.state
		smartAlert = "inactive"
		if state.SMARTAlert == "Yes" {
			smartAlert = "active"
		}
	}
	m.driveErrors.ObserveFields(map[string]metrix.SampleValue{
		"media":               state.MediaErrors.reading(),
		"other":               state.OtherErrors.reading(),
		"predictive_failures": state.PredictiveFailures.reading(),
	}, tracked.labels)
	m.driveSMARTAlert.ObserveFields(activeState(drive != nil, smartAlert, smartAlertStates), tracked.labels)
	if tracked.hasTemperature {
		observeTemperature(m.drive, tracked.labels, parseTemperature(state.Temperature))
	}
}

func observeTemperature(gauge metrix.SnapshotMeasureSetGauge, labels metrix.LabelSet, temperature float64) {
	gauge.ObserveFields(map[string]metrix.SampleValue{
		"temperature": temperature,
	}, labels)
}

// activeState returns 1 for the active state and 0 for the others, or a gap for all states if the state is unknown.
func activeState(known bool, active string, states []string) map[string]metrix.SampleValue {
	values := make(map[string]metrix.SampleValue, len(states))
	for _, state := range states {
		switch {
		case !known:
			values[state] = math.NaN()
		case state == active:
			values[state] = 1
		default:
			values[state] = 0
		}
	}
	return values
}
