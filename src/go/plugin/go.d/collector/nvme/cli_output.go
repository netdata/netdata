// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package nvme

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// nvmeList is the output of `nvme list --output-format=json`.
type nvmeList struct {
	Devices []nvmeListDevice
}

// nvmeListDevice is one namespace device with the identity of its controller.
// Transport and Address are listed from nvme-cli 2.11 on.
type nvmeListDevice struct {
	DevicePath   string
	ModelNumber  string
	SerialNumber string
	Firmware     string
	Transport    string
	Address      string
	PhysicalSize nvmeNumber // namespace size in bytes
}

// UnmarshalJSON accepts both list formats. Before 2.11, nvme-cli lists one entry per
// namespace with its device path. From 2.11 on, it nests namespaces under subsystems
// and controllers, without the /dev/ prefix.
func (l *nvmeList) UnmarshalJSON(b []byte) error {
	var v struct {
		Devices []struct {
			DevicePath   string     `json:"DevicePath"`
			ModelNumber  string     `json:"ModelNumber"`
			SerialNumber string     `json:"SerialNumber"`
			Firmware     string     `json:"Firmware"`
			PhysicalSize nvmeNumber `json:"PhysicalSize"`
			Subsystems   []struct {
				Controllers []struct {
					ModelNumber  string `json:"ModelNumber"`
					SerialNumber string `json:"SerialNumber"`
					Firmware     string `json:"Firmware"`
					Transport    string `json:"Transport"`
					Address      string `json:"Address"`
					Namespaces   []struct {
						NameSpace    string     `json:"NameSpace"`
						PhysicalSize nvmeNumber `json:"PhysicalSize"`
					} `json:"Namespaces"`
				} `json:"Controllers"`
			} `json:"Subsystems"`
		} `json:"Devices"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}

	l.Devices = l.Devices[:0]
	for _, dev := range v.Devices {
		if dev.DevicePath != "" {
			l.Devices = append(l.Devices, nvmeListDevice{
				DevicePath:   dev.DevicePath,
				ModelNumber:  dev.ModelNumber,
				SerialNumber: dev.SerialNumber,
				Firmware:     dev.Firmware,
				PhysicalSize: dev.PhysicalSize,
			})
			continue
		}
		for _, subsystem := range dev.Subsystems {
			for _, controller := range subsystem.Controllers {
				for _, ns := range controller.Namespaces {
					path := ns.NameSpace
					if !strings.HasPrefix(path, "/dev/") {
						path = "/dev/" + path
					}
					l.Devices = append(l.Devices, nvmeListDevice{
						DevicePath:   path,
						ModelNumber:  controller.ModelNumber,
						SerialNumber: controller.SerialNumber,
						Firmware:     controller.Firmware,
						Transport:    controller.Transport,
						Address:      controller.Address,
						PhysicalSize: ns.PhysicalSize,
					})
				}
			}
		}
	}
	return nil
}

// nvmeSmartLog is the output of `nvme smart-log --output-format=json`: the SMART / Health
// Information log page, see "Health Information Log Page" in the NVMe Base Specification
// https://nvmexpress.org/developers/nvme-specification/
type nvmeSmartLog struct {
	CriticalWarning    criticalWarning `json:"critical_warning"`
	Temperature        nvmeNumber      `json:"temperature"`
	AvailSpare         nvmeNumber      `json:"avail_spare"`
	SpareThresh        nvmeNumber      `json:"spare_thresh"`
	PercentUsed        nvmeNumber      `json:"percent_used"`
	DataUnitsRead      nvmeNumber      `json:"data_units_read"`
	DataUnitsWritten   nvmeNumber      `json:"data_units_written"`
	PowerCycles        nvmeNumber      `json:"power_cycles"`
	PowerOnHours       nvmeNumber      `json:"power_on_hours"`
	UnsafeShutdowns    nvmeNumber      `json:"unsafe_shutdowns"`
	MediaErrors        nvmeNumber      `json:"media_errors"`
	NumErrLogEntries   nvmeNumber      `json:"num_err_log_entries"`
	WarningTempTime    nvmeNumber      `json:"warning_temp_time"`
	CriticalCompTime   nvmeNumber      `json:"critical_comp_time"`
	ThmTemp1TransCount nvmeNumber      `json:"thm_temp1_trans_count"`
	ThmTemp2TransCount nvmeNumber      `json:"thm_temp2_trans_count"`
	ThmTemp1TotalTime  nvmeNumber      `json:"thm_temp1_total_time"`
	ThmTemp2TotalTime  nvmeNumber      `json:"thm_temp2_total_time"`
}

// criticalWarning is the warning bit mask. nvme-cli 2.11 wraps it in an object;
// earlier versions print it directly, sometimes as a quoted number.
type criticalWarning struct {
	Value nvmeNumber `json:"value"`
}

func (w *criticalWarning) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '{' {
		type plain criticalWarning
		return json.Unmarshal(b, (*plain)(w))
	}
	return w.Value.UnmarshalJSON(b)
}

// nvmeNumber keeps a value as printed. nvme-cli 2.1.1 prints some numbers as strings.
type nvmeNumber string

func (n *nvmeNumber) UnmarshalJSON(b []byte) error {
	*n = nvmeNumber(bytes.Trim(b, `"`))
	return nil
}

// integer returns the value truncated to a whole number, the precision the charts use,
// or NaN when the value is missing or not a number.
func (n nvmeNumber) integer() float64 {
	v, err := strconv.ParseFloat(string(n), 64)
	if err != nil || math.IsInf(v, 0) {
		return math.NaN()
	}
	return math.Trunc(v)
}
