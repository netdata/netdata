// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package nvme

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const (
	// The log counts data in units of 1000 512-byte blocks.
	bytesPerDataUnit = 1000 * 512
	// The log reports the composite temperature in kelvins.
	kelvinToCelsius = 273.15
)

// smartValues is a SMART log in the units Netdata shows. NaN marks a value the log
// does not report or that is not a number.
type smartValues struct {
	temperature        float64 // Celsius
	percentageUsed     float64
	availableSpare     float64
	spareThreshold     float64
	dataRead           float64 // bytes
	dataWritten        float64 // bytes
	powerCycles        float64
	powerOnTime        float64 // seconds
	unsafeShutdowns    float64
	mediaErrors        float64
	errorLogEntries    float64
	warningTempTime    float64 // seconds
	criticalTempTime   float64 // seconds
	thmTemp1TransCount float64
	thmTemp2TransCount float64
	thmTemp1TotalTime  float64 // seconds
	thmTemp2TotalTime  float64 // seconds
	criticalWarnings   float64 // bit mask
}

func newSmartValues(log *nvmeSmartLog) smartValues {
	return smartValues{
		temperature:        math.Trunc(log.Temperature.integer() - kelvinToCelsius),
		percentageUsed:     log.PercentUsed.integer(),
		availableSpare:     log.AvailSpare.integer(),
		spareThreshold:     log.SpareThresh.integer(),
		dataRead:           log.DataUnitsRead.integer() * bytesPerDataUnit,
		dataWritten:        log.DataUnitsWritten.integer() * bytesPerDataUnit,
		powerCycles:        log.PowerCycles.integer(),
		powerOnTime:        log.PowerOnHours.integer() * 3600,
		unsafeShutdowns:    log.UnsafeShutdowns.integer(),
		mediaErrors:        log.MediaErrors.integer(),
		errorLogEntries:    log.NumErrLogEntries.integer(),
		warningTempTime:    log.WarningTempTime.integer() * 60,
		criticalTempTime:   log.CriticalCompTime.integer() * 60,
		thmTemp1TransCount: log.ThmTemp1TransCount.integer(),
		thmTemp2TransCount: log.ThmTemp2TransCount.integer(),
		thmTemp1TotalTime:  log.ThmTemp1TotalTime.integer(),
		thmTemp2TotalTime:  log.ThmTemp2TotalTime.integer(),
		criticalWarnings:   log.CriticalWarning.Value.integer(),
	}
}

// writeLog records one controller's SMART values. Nil, from a failed read,
// records every field as unavailable.
func (m *controllerMetrics) writeLog(labels metrix.LabelSet, v *smartValues) {
	if v == nil {
		var gaps [len(smartFields)]metrix.SampleValue
		for i := range gaps {
			gaps[i] = math.NaN()
		}
		m.smart.ObservePoint(metrix.MeasureSetPoint{
			Values: gaps[:],
		}, labels)
		return
	}

	warningBit := func(n uint) metrix.SampleValue {
		if math.IsNaN(v.criticalWarnings) {
			return math.NaN()
		}
		return float64((uint64(v.criticalWarnings) >> n) & 1)
	}

	m.smart.ObserveFields(map[string]metrix.SampleValue{
		"temperature":                                  v.temperature,
		"percentage_used":                              v.percentageUsed,
		"available_spare":                              v.availableSpare,
		"data_units_read":                              v.dataRead,
		"data_units_written":                           v.dataWritten,
		"power_cycles":                                 v.powerCycles,
		"power_on_time":                                v.powerOnTime,
		"unsafe_shutdowns":                             v.unsafeShutdowns,
		"media_errors":                                 v.mediaErrors,
		"num_err_log_entries":                          v.errorLogEntries,
		"warning_temp_time":                            v.warningTempTime,
		"critical_comp_time":                           v.criticalTempTime,
		"thm_temp1_trans_count":                        v.thmTemp1TransCount,
		"thm_temp2_trans_count":                        v.thmTemp2TransCount,
		"thm_temp1_total_time":                         v.thmTemp1TotalTime,
		"thm_temp2_total_time":                         v.thmTemp2TotalTime,
		"critical_warning_available_spare":             warningBit(0),
		"critical_warning_temp_threshold":              warningBit(1),
		"critical_warning_nvm_subsystem_reliability":   warningBit(2),
		"critical_warning_read_only":                   warningBit(3),
		"critical_warning_volatile_mem_backup_failed":  warningBit(4),
		"critical_warning_persistent_memory_read_only": warningBit(5),
	}, labels)
}
