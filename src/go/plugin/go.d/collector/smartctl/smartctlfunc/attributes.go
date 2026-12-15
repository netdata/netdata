// SPDX-License-Identifier: GPL-3.0-or-later

package smartctlfunc

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smartctl/internal/disks"
)

// attributesResponse lists the attributes of the selected device, or of every
// device.
func attributesResponse(s *disks.Snapshot, device string) *funcapi.FunctionResponse {
	columns := attributeColumns()
	tableColumns := funcapi.Columns(columns, func(c funcapi.ColumnMeta) funcapi.ColumnMeta { return c }).BuildColumns()
	tableColumns["rowOptions"] = rowOptionsColumn(len(columns))

	// Not nil: the table schema requires an array, also for NVMe and SCSI devices.
	rows := make([][]any, 0)
	for _, d := range s.Disks {
		if d.Reading == nil || (device != allDevices && d.Key != device) {
			continue
		}
		for _, a := range d.Reading.Attributes {
			rows = append(rows, attributeRow(d, a))
		}
	}
	return &funcapi.FunctionResponse{
		Status:            200,
		Columns:           tableColumns,
		Data:              rows,
		DefaultSortColumn: "Device",
		Help: "ATA SMART attributes from each disk's last successful read. NVMe and SCSI devices report no " +
			"attribute table: see SMART Disks. An attribute fails when its value is at or below a nonzero threshold.",
		RequiredParams: []funcapi.ParamConfig{deviceParam(s)},
	}
}

// attributeColumns lists the data columns in attributeRow order.
func attributeColumns() []funcapi.ColumnMeta {
	device := textColumn("Device", "Device name smartctl reads", true)
	device.Sticky = true

	return []funcapi.ColumnMeta{
		keyColumn("Device Key from SMART Disks and the attribute ID"),
		device,
		textColumn("Model", "Device model", false),
		numberColumn("ID", "Attribute ID", "", true),
		textColumn("Attribute", "Attribute name from the smartctl drive database", true),
		numberColumn("Value", "Normalized value; higher is better", "", true),
		numberColumn("Worst", "Lowest normalized value recorded", "", true),
		numberColumn("Threshold", "The attribute fails at or below this value; 0 never fails", "", true),
		numberColumn("Margin", "Value minus a nonzero threshold; blank when the attribute cannot fail", "", true),
		textColumn("Raw", "Raw value as smartctl prints it; its meaning depends on the vendor", true),
		numberColumn("Raw value", "Leading number of the raw value, as the attribute charts show it", "", false),
		textColumn("Type", "Pre-fail: failing predicts imminent failure. Old age: failing means wear", true),
		textColumn("Updated", "Always: updated in normal operation. Offline: by offline data collection", false),
		textColumn("When failed", "Now: at or below the threshold now. In the past: was at or below it before", true),
		timestampColumn("Read at", "When these values were read", false),
	}
}

func attributeRow(d disks.Disk, a disks.Attribute) []any {
	attrType, updated := "Old age", "Offline"
	if a.Prefailure {
		attrType = "Pre-fail"
	}
	if a.UpdatedOnline {
		updated = "Always"
	}
	var margin, whenFailed any
	if a.Value != nil && a.Threshold != nil && *a.Threshold > 0 {
		margin = *a.Value - *a.Threshold
	}
	severity := severityNormal
	switch a.WhenFailed {
	case "now":
		whenFailed, severity = "Now", severityCritical
	case "past":
		whenFailed, severity = "In the past", severityWarning
	}
	return []any{
		fmt.Sprintf("%s|%d", d.Key, a.ID),
		d.Name,
		text(d.Reading.Model),
		a.ID,
		text(a.Name),
		number(a.Value),
		number(a.Worst),
		number(a.Threshold),
		margin,
		text(a.Raw),
		number(a.RawValue),
		attrType,
		updated,
		whenFailed,
		d.Reading.ReadAt.UnixMilli(),
		map[string]string{"severity": severity},
	}
}
