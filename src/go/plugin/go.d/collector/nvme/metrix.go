// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package nvme

import (
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// controllerMetrics holds one SMART snapshot per listed controller. A snapshot
// MeasureSet gauge is the instrument that can record unavailable fields, so a
// controller whose log cannot be read keeps its charts with gaps. The rate
// charts select the incremental algorithm in charts.yaml.
type controllerMetrics struct {
	meter metrix.SnapshotMeter
	smart metrix.SnapshotMeasureSetGauge
}

var smartFields = [...]metrix.MeasureFieldSpec{
	{Name: "temperature"},
	{Name: "percentage_used"},
	{Name: "available_spare"},
	{Name: "data_units_read"},
	{Name: "data_units_written"},
	{Name: "power_cycles"},
	{Name: "power_on_time"},
	{Name: "unsafe_shutdowns"},
	{Name: "media_errors"},
	{Name: "num_err_log_entries"},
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

func newControllerMetrics(store metrix.CollectorStore) controllerMetrics {
	meter := store.Write().SnapshotMeter("")
	return controllerMetrics{
		meter: meter,
		smart: meter.MeasureSetGauge("smart", metrix.WithMeasureSetFields(smartFields[:]...)),
	}
}

// controllerLabels returns the chart labels of a controller: its device name,
// such as nvme0, and its model.
func (m *controllerMetrics) controllerLabels(path, model string) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "device",
			Value: filepath.Base(path),
		},
		metrix.Label{
			Key:   "model_number",
			Value: model,
		},
	)
}
