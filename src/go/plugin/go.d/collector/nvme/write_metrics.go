// SPDX-License-Identifier: GPL-3.0-or-later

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

// writeLog records one controller's SMART log. A nil log, from a failed read,
// records every field as unavailable.
func (m *controllerMetrics) writeLog(labels metrix.LabelSet, log *nvmeSmartLog) {
	if log == nil {
		var gaps [len(smartFields)]metrix.SampleValue
		for i := range gaps {
			gaps[i] = math.NaN()
		}
		m.smart.ObservePoint(metrix.MeasureSetPoint{
			Values: gaps[:],
		}, labels)
		return
	}

	warnings := log.CriticalWarning.Value.integer()
	warningBit := func(n uint) metrix.SampleValue {
		if math.IsNaN(warnings) {
			return math.NaN()
		}
		return float64((uint64(warnings) >> n) & 1)
	}

	m.smart.ObserveFields(map[string]metrix.SampleValue{
		"temperature":                                  math.Trunc(log.Temperature.integer() - kelvinToCelsius),
		"percentage_used":                              log.PercentUsed.integer(),
		"available_spare":                              log.AvailSpare.integer(),
		"data_units_read":                              log.DataUnitsRead.integer() * bytesPerDataUnit,
		"data_units_written":                           log.DataUnitsWritten.integer() * bytesPerDataUnit,
		"power_cycles":                                 log.PowerCycles.integer(),
		"power_on_time":                                log.PowerOnHours.integer() * 3600,
		"unsafe_shutdowns":                             log.UnsafeShutdowns.integer(),
		"media_errors":                                 log.MediaErrors.integer(),
		"num_err_log_entries":                          log.NumErrLogEntries.integer(),
		"warning_temp_time":                            log.WarningTempTime.integer() * 60,
		"critical_comp_time":                           log.CriticalCompTime.integer() * 60,
		"thm_temp1_trans_count":                        log.ThmTemp1TransCount.integer(),
		"thm_temp2_trans_count":                        log.ThmTemp2TransCount.integer(),
		"thm_temp1_total_time":                         log.ThmTemp1TotalTime.integer(),
		"thm_temp2_total_time":                         log.ThmTemp2TotalTime.integer(),
		"critical_warning_available_spare":             warningBit(0),
		"critical_warning_temp_threshold":              warningBit(1),
		"critical_warning_nvm_subsystem_reliability":   warningBit(2),
		"critical_warning_read_only":                   warningBit(3),
		"critical_warning_volatile_mem_backup_failed":  warningBit(4),
		"critical_warning_persistent_memory_read_only": warningBit(5),
	}, labels)
}
