// SPDX-License-Identifier: GPL-3.0-or-later

package nvme

import (
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Only a snapshot MeasureSet gauge can keep a listed controller's charts alive
// with gaps. The four rate charts select incremental explicitly in charts.yaml.
type deviceMetrics struct {
	meter metrix.SnapshotMeter
	smart metrix.SnapshotMeasureSetGauge
}

var smartFields = [...]metrix.MeasureFieldSpec{
	{Name: "temperature"},
	{Name: "percentage_used"},
	{Name: "available_spare"},
	{Name: "data_units_read"},
	{Name: "data_units_written"},
	{Name: "host_read_commands"},
	{Name: "host_write_commands"},
	{Name: "power_cycles"},
	{Name: "power_on_time"},
	{Name: "unsafe_shutdowns"},
	{Name: "media_errors"},
	{Name: "num_err_log_entries"},
	{Name: "controller_busy_time"},
	{Name: "warning_temp_time"},
	{Name: "critical_comp_time"},
	{Name: "thm_temp1_trans_count"},
	{Name: "thm_temp2_trans_count"},
	{Name: "thm_temp1_total_time"},
	{Name: "thm_temp2_total_time"},
	{Name: "critical_warning_available_spare"},
	{Name: "critical_warning_temp_threshold"},
	{Name: "critical_warning_nvm_subsystem_reliability"},
	{Name: "critical_warning_read_only"},
	{Name: "critical_warning_volatile_mem_backup_failed"},
	{Name: "critical_warning_persistent_memory_read_only"},
}

func newDeviceMetrics(store metrix.CollectorStore) deviceMetrics {
	meter := store.Write().SnapshotMeter("")
	return deviceMetrics{
		meter: meter,
		smart: meter.MeasureSetGauge("smart", metrix.WithMeasureSetFields(smartFields[:]...)),
	}
}

func (m *deviceMetrics) observe(labels metrix.LabelSet, log *nvmeDeviceSmartLog) {
	if log == nil {
		var gaps [len(smartFields)]float64
		for i := range gaps {
			gaps[i] = math.NaN()
		}
		m.smart.ObservePoint(metrix.MeasureSetPoint{
			Values: gaps[:],
		}, labels)
		return
	}

	const bytesPerDataUnit = 1000 * 512
	warnings := log.CriticalWarning.Value.integer()
	bit := func(n uint) float64 {
		if math.IsNaN(warnings) {
			return math.NaN()
		}
		return float64((uint64(warnings) >> n) & 1)
	}
	m.smart.ObserveFields(map[string]metrix.SampleValue{
		"temperature":                                  math.Trunc(log.Temperature.integer() - 273.15),
		"percentage_used":                              log.PercentUsed.integer(),
		"available_spare":                              log.AvailSpare.integer(),
		"data_units_read":                              log.DataUnitsRead.integer() * bytesPerDataUnit,
		"data_units_written":                           log.DataUnitsWritten.integer() * bytesPerDataUnit,
		"host_read_commands":                           log.HostReadCommands.integer(),
		"host_write_commands":                          log.HostWriteCommands.integer(),
		"power_cycles":                                 log.PowerCycles.integer(),
		"power_on_time":                                log.PowerOnHours.integer() * 3600,
		"unsafe_shutdowns":                             log.UnsafeShutdowns.integer(),
		"media_errors":                                 log.MediaErrors.integer(),
		"num_err_log_entries":                          log.NumErrLogEntries.integer(),
		"controller_busy_time":                         log.ControllerBusyTime.integer() * 60,
		"warning_temp_time":                            log.WarningTempTime.integer() * 60,
		"critical_comp_time":                           log.CriticalCompTime.integer() * 60,
		"thm_temp1_trans_count":                        log.ThmTemp1TransCount.integer(),
		"thm_temp2_trans_count":                        log.ThmTemp2TransCount.integer(),
		"thm_temp1_total_time":                         log.ThmTemp1TotalTime.integer(),
		"thm_temp2_total_time":                         log.ThmTemp2TotalTime.integer(),
		"critical_warning_available_spare":             bit(0),
		"critical_warning_temp_threshold":              bit(1),
		"critical_warning_nvm_subsystem_reliability":   bit(2),
		"critical_warning_read_only":                   bit(3),
		"critical_warning_volatile_mem_backup_failed":  bit(4),
		"critical_warning_persistent_memory_read_only": bit(5),
	}, labels)
}

// The v1 charts use whole units. Keep unavailable fields distinct from measured zero.
func (n nvmeNumber) integer() float64 {
	v, err := strconv.ParseFloat(string(n), 64)
	if err != nil || math.IsInf(v, 0) {
		return math.NaN()
	}
	return math.Trunc(v)
}
