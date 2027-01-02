// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

func newSmartDevice(deviceData *gjson.Result) *smartDevice {
	return &smartDevice{
		data: deviceData,
	}
}

type smartDevice struct {
	data      *gjson.Result
	extraType string
}

// hasIdentity reports whether the response names the device and its type.
func (d *smartDevice) hasIdentity() bool {
	return d.deviceName() != "" && d.deviceType() != ""
}

func (d *smartDevice) deviceName() string {
	v := d.data.Get("device.name").String()
	return strings.TrimPrefix(v, "/dev/")
}

func (d *smartDevice) deviceType() string {
	reported := d.data.Get("device.type").String()
	// Controllers may report only the base type (cciss) for every slot
	// on a volume. Keep the configured selector in both chart IDs and labels.
	if base, _, ok := strings.Cut(d.extraType, ","); ok && base == reported {
		return d.extraType
	}
	return reported
}

func (d *smartDevice) isSCSI() bool {
	// Controllers can expose SCSI disks under their own type. Fall back
	// to the reported type for smartctl output without a protocol.
	protocol := d.data.Get("device.protocol").String()
	return protocol == "SCSI" || (protocol == "" && d.data.Get("device.type").String() == "scsi")
}

func (d *smartDevice) serialNumber() string {
	return d.data.Get("serial_number").String()
}

func (d *smartDevice) modelName() string {
	for _, s := range []string{"model_name", "scsi_model_name"} {
		if v := d.data.Get(s); v.Exists() {
			return v.String()
		}
	}
	return "unknown"
}

func (d *smartDevice) powerOnTime() (int64, bool) {
	h := d.data.Get("power_on_time.hours")
	if !h.Exists() {
		return 0, false
	}
	m := d.data.Get("power_on_time.minutes")
	return h.Int()*60*60 + m.Int()*60, true
}

func (d *smartDevice) temperature() (int64, bool) {
	v := d.data.Get("temperature.current")
	return v.Int(), v.Exists()
}

func (d *smartDevice) percentageUsedEndurance() (int64, bool) {
	// The generic endurance_used field can be derived from vendor SMART attributes.
	// Only use the standard ATA Device Statistics or SCSI Solid State Media reading.
	var v gjson.Result
	switch d.data.Get("device.protocol").String() {
	case "ATA", "ATA+SCSI":
		entry := d.data.Get("ata_device_statistics.pages.#(number==7).table.#(offset==8)")
		if valid := entry.Get("flags.valid"); valid.Exists() && !valid.Bool() {
			return 0, false
		}
		v = entry.Get("value")
	case "SCSI":
		v = d.data.Get("scsi_percentage_used_endurance_indicator")
	}
	if v.Type != gjson.Number {
		return 0, false
	}
	// Both indicators are unsigned bytes and can exceed 100% of rated endurance.
	used, err := strconv.ParseUint(v.Raw, 10, 8)
	return int64(used), err == nil
}

func (d *smartDevice) powerCycleCount() (int64, bool) {
	for _, s := range []string{"power_cycle_count", "scsi_start_stop_cycle_counter.accumulated_start_stop_cycles"} {
		if v := d.data.Get(s); v.Exists() {
			return v.Int(), true
		}
	}
	return 0, false
}

func (d *smartDevice) smartStatusPassed() (bool, bool) {
	v := d.data.Get("smart_status.passed")
	return v.Bool(), v.Exists()
}

// ataSmartErrorLogCount returns the number of errors the device has logged
// over its lifetime. `smartctl --all` reports it in the summary error log.
// `--xall` reports it in the extended comprehensive error log and reads the
// summary log only when the extended log is unsupported or unreadable.
func (d *smartDevice) ataSmartErrorLogCount() (int64, bool) {
	for _, s := range []string{"ata_smart_error_log.summary.count", "ata_smart_error_log.extended.count"} {
		if v := d.data.Get(s); v.Exists() {
			return v.Int(), true
		}
	}
	return 0, false
}

func (d *smartDevice) ataSmartAttributeTable() ([]*smartAttribute, bool) {
	table := d.data.Get("ata_smart_attributes.table")
	if !table.Exists() || !table.IsArray() {
		return nil, false
	}

	var attrs []*smartAttribute

	for _, data := range table.Array() {
		attrs = append(attrs, newSmartDeviceAttribute(data))
	}

	return attrs, true
}

func newSmartDeviceAttribute(attrData gjson.Result) *smartAttribute {
	return &smartAttribute{
		data: attrData,
	}
}

type smartAttribute struct {
	data gjson.Result
}

func (a *smartAttribute) id() string {
	return a.data.Get("id").String()
}

func (a *smartAttribute) name() string {
	return a.data.Get("name").String()
}

func (a *smartAttribute) value() string {
	return a.data.Get("value").String()
}

func (a *smartAttribute) rawString() string {
	return a.data.Get("raw.string").String()
}
