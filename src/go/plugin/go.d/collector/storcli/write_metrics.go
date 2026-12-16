// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"math"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) writeMetrics(s *sample) {
	for id, charts := range c.controllers {
		c.metrics.writeController(charts, s.driver, s.controllers[id])
	}
	for wwn, charts := range c.drives {
		c.metrics.writeDrive(charts, s.drives[wwn].state)
	}
}

func (m *collectorMetrics) writeController(charts *controllerCharts, driver string, info *controllerInfo) {
	health := []float64{math.NaN(), math.NaN()}
	var status string
	if info != nil {
		status = strings.ToLower(info.Status.ControllerStatus)
		healthy := status == "optimal"
		if driver == driverNameSas {
			healthy = status == "ok"
		}
		health[0], health[1] = flag(healthy), flag(!healthy)
	}
	m.health.ObservePoint(metrix.MeasureSetPoint{
		Values: health,
	}, charts.labels)

	if charts.driver == driverNameMegaraid {
		var values []float64
		if info != nil && driver == driverNameMegaraid {
			// An unrecognized status is unhealthy with all four detail flags clear.
			healthy, unhealthy, na := bbuStatus(info.Status.BBUStatus)
			values = []float64{
				flag(status == "optimal"),
				flag(status == "degraded"),
				flag(status == "partially_degraded"),
				flag(status == "failed"),
				healthy, unhealthy, na,
			}
		} else {
			values = unavailable(len(megaRAIDFields))
		}
		m.megaRAID.ObservePoint(metrix.MeasureSetPoint{
			Values: values,
		}, charts.labels)
	} else if charts.roc {
		temp := math.NaN()
		if info != nil && driver == driverNameSas && info.hasROCSensor() {
			temp = float64(info.HwCfg.ROCTemperatureC)
		}
		m.roc.ObservePoint(metrix.MeasureSetPoint{
			Values: []float64{temp},
		}, charts.labels)
	}

	for i, labels := range charts.bbus {
		temp := math.NaN()
		if info != nil && driver == driverNameMegaraid && i < len(info.BBUInfo) {
			temp = number(getTemperature(info.BBUInfo[i].Temp))
		}
		m.bbu.ObservePoint(metrix.MeasureSetPoint{
			Values: []float64{temp},
		}, labels)
	}
}

func (m *collectorMetrics) writeDrive(charts *driveCharts, state *driveState) {
	var values []float64
	if state != nil {
		alert := state.SmartAlertFlagged == "Yes"
		values = []float64{
			number(string(state.MediaErrorCount)),
			number(string(state.OtherErrorCount)),
			number(string(state.PredictiveFailureCount)),
			flag(alert), flag(!alert),
		}
	} else {
		values = unavailable(len(driveFields))
	}
	m.drive.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	}, charts.labels)

	if charts.temperature {
		temp := math.NaN()
		if state != nil {
			temp = number(getTemperature(state.DriveTemperature))
		}
		m.driveTemperature.ObservePoint(metrix.MeasureSetPoint{
			Values: []float64{temp},
		}, charts.labels)
	}
}

func bbuStatus(status *storNumber) (healthy, unhealthy, na float64) {
	if status == nil {
		return math.NaN(), math.NaN(), math.NaN()
	}
	switch *status {
	case "0", "8", "4096": // Includes a charging battery.
		return 1, 0, 0
	case "NA", "N/A":
		return 0, 0, 1
	default:
		return 0, 1, 0
	}
}

func unavailable(n int) []float64 {
	values := make([]float64, n)
	for i := range values {
		values[i] = math.NaN()
	}
	return values
}

func number(s string) float64 {
	v, ok := parseInt(s)
	if !ok {
		return math.NaN()
	}
	return float64(v)
}

func flag(active bool) float64 {
	if active {
		return 1
	}
	return 0
}
