// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smartctl/internal/disks"
)

// deviceReport is what the polls learned about one scanned device. Only the
// collection goroutine changes it; the Functions read copies in snapshots.
type deviceReport struct {
	state     disks.State
	message   string
	checkedAt time.Time
	reading   *disks.Reading // the last successful read; never modified
}

// publishSnapshot publishes every monitored device with its last poll outcome.
// A changed inventory forces a poll in the same cycle, so every published
// device has been polled.
func (c *Collector) publishSnapshot() {
	s := &disks.Snapshot{
		Disks: make([]disks.Disk, 0, len(c.scannedDevices)),
	}
	for _, key := range slices.Sorted(maps.Keys(c.scannedDevices)) {
		dev := c.scannedDevices[key]
		disk := disks.Disk{
			Key:  key,
			Name: dev.name,
			Type: dev.typ,
		}
		if r := c.reports[key]; r != nil {
			disk.State, disk.Message, disk.CheckedAt, disk.Reading = r.state, r.message, r.checkedAt, r.reading
		}
		s.Disks = append(s.Disks, disk)
	}
	c.snapshot.Store(s)
}

// newReading copies the values the Functions show from one smartctl response.
func newReading(dev *smartDevice, readAt time.Time) *disks.Reading {
	data := dev.data
	nvme := data.Get("nvme_smart_health_information_log")
	r := &disks.Reading{
		ReadAt:          readAt,
		Protocol:        text(data.Get("device.protocol")),
		Model:           firstString(data, "model_name", "scsi_model_name"),
		Serial:          text(data.Get("serial_number")),
		Firmware:        firstString(data, "firmware_version", "scsi_revision"),
		WWN:             deviceWWN(data),
		Capacity:        optInt(data.Get("user_capacity.bytes")),
		RotationRate:    optInt(data.Get("rotation_rate")),
		LinkSpeed:       text(data.Get("interface_speed.current.string")),
		MaxLinkSpeed:    text(data.Get("interface_speed.max.string")),
		SmartPassed:     optBool(data.Get("smart_status.passed")),
		Temperature:     optInt(data.Get("temperature.current")),
		ErrorLogEntries: optInt(data.Get("ata_smart_error_log.summary.count")),
		SelfTest:        text(data.Get("ata_smart_data.self_test.status.string")),
		SelfTestPassed:  optBool(data.Get("ata_smart_data.self_test.status.passed")),
		CriticalWarning: optInt(nvme.Get("critical_warning")),
		AvailableSpare:  optInt(nvme.Get("available_spare")),
		MediaErrors:     optInt(nvme.Get("media_errors")),
		GrownDefects:    optInt(data.Get("scsi_grown_defect_list")),
		Attributes:      readingAttributes(data.Get("ata_smart_attributes.table")),
	}
	if v, ok := dev.powerOnTime(); ok {
		r.PowerOnTime = &v
	}
	if v, ok := dev.powerCycleCount(); ok {
		r.PowerCycles = &v
	}
	if v, ok := dev.percentageUsedEndurance(); ok {
		r.EnduranceUsed = &v
	} else {
		r.EnduranceUsed = optInt(nvme.Get("percentage_used"))
	}
	if r.ErrorLogEntries == nil {
		r.ErrorLogEntries = optInt(nvme.Get("num_err_log_entries"))
	}
	return r
}

func readingAttributes(table gjson.Result) []disks.Attribute {
	var attrs []disks.Attribute
	for _, row := range table.Array() {
		raw := text(row.Get("raw.string"))
		attr := disks.Attribute{
			ID:            row.Get("id").Int(),
			Name:          text(row.Get("name")),
			Value:         optInt(row.Get("value")),
			Worst:         optInt(row.Get("worst")),
			Threshold:     optInt(row.Get("thresh")),
			Raw:           raw,
			Prefailure:    row.Get("flags.prefailure").Bool(),
			UpdatedOnline: row.Get("flags.updated_online").Bool(),
			WhenFailed:    text(row.Get("when_failed")),
		}
		// Decode the raw value the same way as the attribute charts.
		lead, _, _ := strings.Cut(strings.TrimSpace(raw), " ")
		if v, err := strconv.ParseInt(lead, 10, 64); err == nil {
			attr.RawValue = &v
		}
		attrs = append(attrs, attr)
	}
	return attrs
}

// deviceWWN formats the ATA World Wide Name as smartctl prints it, or returns
// the SCSI logical unit ID.
func deviceWWN(data *gjson.Result) string {
	if wwn := data.Get("wwn"); wwn.Exists() {
		return fmt.Sprintf("%x %06x %09x", wwn.Get("naa").Uint(), wwn.Get("oui").Uint(), wwn.Get("id").Uint())
	}
	return text(data.Get("logical_unit_id"))
}

func firstString(data *gjson.Result, paths ...string) string {
	for _, path := range paths {
		if v := data.Get(path); v.Exists() {
			return text(v)
		}
	}
	return ""
}

// text copies a string value: gjson strings share the memory of the whole
// response, which a kept Reading would otherwise hold.
func text(v gjson.Result) string { return strings.Clone(v.String()) }

func optInt(v gjson.Result) *int64 {
	if v.Type != gjson.Number {
		return nil
	}
	n := v.Int()
	return &n
}

func optBool(v gjson.Result) *bool {
	if !v.IsBool() {
		return nil
	}
	b := v.Bool()
	return &b
}
