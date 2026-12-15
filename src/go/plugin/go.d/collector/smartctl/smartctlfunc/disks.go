// SPDX-License-Identifier: GPL-3.0-or-later

package smartctlfunc

import (
	"fmt"
	"math/bits"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smartctl/internal/disks"
)

const (
	severityNormal   = "normal"
	severityWarning  = "warning"
	severityCritical = "critical"
)

func disksResponse(s *disks.Snapshot) *funcapi.FunctionResponse {
	columns := diskColumns()
	tableColumns := funcapi.Columns(columns, func(c funcapi.ColumnMeta) funcapi.ColumnMeta { return c }).BuildColumns()
	tableColumns["rowOptions"] = rowOptionsColumn(len(columns))

	rows := make([][]any, 0, len(s.Disks))
	for _, d := range s.Disks {
		rows = append(rows, diskRow(d))
	}
	return &funcapi.FunctionResponse{
		Status:            200,
		Columns:           tableColumns,
		Data:              rows,
		DefaultSortColumn: "Device",
		Help: "One row per monitored disk. Values come from each disk's last successful read; " +
			"State and Read at say how current they are. Opening this table runs no smartctl command.",
		RowLinks: []funcapi.RowLink{{
			Name:     "SMART Attributes",
			Help:     "Show the SMART attributes of this disk",
			Function: attributesFunction,
			Selections: []funcapi.RowLinkSelection{
				{Param: funcapi.JobParamID, Selection: funcapi.JobParamID},
				{Param: paramDevice, Column: "Key"},
			},
		}},
	}
}

// diskColumns lists the data columns in diskRow order.
func diskColumns() []funcapi.ColumnMeta {
	device := textColumn("Device", "Device name smartctl reads", true)
	device.Sticky = true
	problems := textColumn("Problems", "Problems the disk itself reports: a failed health check, attributes "+
		"failing now or in the past, NVMe critical warnings, a failed self-test. None when it reports none", true)
	problems.Wrap = true

	return []funcapi.ColumnMeta{
		keyColumn("Device name and type, percent-encoded; selects the device in SMART Attributes"),
		device,
		textColumn("Type", "Device type smartctl is given, such as sat, nvme or scsi", false),
		textColumn("Protocol", "Protocol smartctl uses: ATA, SCSI or NVMe", false),
		textColumn("Model", "Device model", true),
		textColumn("Serial", "Device serial number", true),
		textColumn("Firmware", "Firmware version", true),
		numberColumn("Capacity", "User capacity", "bytes", true),
		textColumn("Media", "HDD for a rotating disk, SSD for a solid-state or NVMe device", false),
		numberColumn("Rotation rate", "Rotation rate of a hard disk", "rpm", false),
		textColumn("SMART health", "Overall SMART health self-assessment: Passed or Failed", true),
		problems,
		numberColumn("Temperature", "Current temperature", "Celsius", true),
		durationColumn("Power-on time", "Time the disk has been powered on", true),
		numberColumn("Endurance used", "Percentage of the rated endurance used; can exceed 100", "%", true),
		numberColumn("Power cycles", "Power cycles, or start-stop cycles of a SCSI disk", "cycles", false),
		numberColumn("Error log entries", "ATA SMART error log count or NVMe error log entries", "entries", false),
		textColumn("Last self-test", "ATA status of the last or current self-test", false),
		numberColumn("Available spare", "NVMe spare capacity left", "%", false),
		numberColumn("Media errors", "NVMe unrecovered data integrity errors", "errors", false),
		numberColumn("Grown defects", "Defects a SCSI disk added to its defect list", "defects", false),
		textColumn("WWN", "World Wide Name of an ATA disk, or logical unit ID of a SCSI disk", false),
		textColumn("Link speed", "Negotiated SATA link speed", false),
		textColumn("Max link speed", "Fastest SATA link speed the disk supports", false),
		textColumn("State", "Last poll: OK, Low power (skipped so it would not spin up) or Failed", true),
		textColumn("Message", "Why the last poll skipped or could not read the disk", false),
		timestampColumn("Read at", "When the values shown were read", true),
		timestampColumn("Checked at", "When the last poll ran", false),
	}
}

func diskRow(d disks.Disk) []any {
	severity := severityNormal
	if d.State == disks.StateFailed {
		severity = severityWarning
	}
	var problems, readAt any
	r := d.Reading
	if r != nil {
		list, problemSeverity := diskProblems(r)
		problems, readAt = list, r.ReadAt.UnixMilli()
		if problemSeverity != severityNormal {
			severity = problemSeverity
		}
	} else {
		r = &disks.Reading{} // no poll has read the device: its cells stay blank
	}
	return []any{
		deviceID(d),
		d.Name,
		d.Type,
		text(r.Protocol),
		text(r.Model),
		text(r.Serial),
		text(r.Firmware),
		number(r.Capacity),
		media(r),
		rotationRate(r.RotationRate),
		health(r.SmartPassed),
		problems,
		number(r.Temperature),
		number(r.PowerOnTime),
		number(r.EnduranceUsed),
		number(r.PowerCycles),
		number(r.ErrorLogEntries),
		text(r.SelfTest),
		number(r.AvailableSpare),
		number(r.MediaErrors),
		number(r.GrownDefects),
		text(r.WWN),
		text(r.LinkSpeed),
		text(r.MaxLinkSpeed),
		string(d.State),
		text(d.Message),
		readAt,
		timestamp(d.CheckedAt),
		map[string]string{"severity": severity},
	}
}

// diskProblems lists the problems the disk reports, most severe first, and
// the row severity they imply.
func diskProblems(r *disks.Reading) (string, string) {
	var critical, warning []string
	if r.SmartPassed != nil && !*r.SmartPassed {
		critical = append(critical, "SMART health check failed")
	}
	for _, a := range r.Attributes {
		switch a.WhenFailed {
		case "now":
			critical = append(critical, a.Name+" failing now")
		case "past":
			warning = append(warning, a.Name+" failed in the past")
		}
	}
	if r.CriticalWarning != nil {
		critical = append(critical, nvmeCriticalWarnings(*r.CriticalWarning)...)
	}
	if r.SelfTestPassed != nil && !*r.SelfTestPassed {
		critical = append(critical, "last self-test failed: "+r.SelfTest)
	}

	switch {
	case len(critical) > 0:
		return strings.Join(append(critical, warning...), "; "), severityCritical
	case len(warning) > 0:
		return strings.Join(warning, "; "), severityWarning
	default:
		return "None", severityNormal
	}
}

// nvmeCriticalWarningBits names the Critical Warning bits of the NVMe
// SMART / Health Information log page.
var nvmeCriticalWarningBits = []string{
	"NVMe available spare below threshold",
	"NVMe temperature outside its thresholds",
	"NVMe reliability degraded",
	"NVMe media is read-only",
	"NVMe volatile memory backup failed",
	"NVMe persistent memory region is read-only",
}

func nvmeCriticalWarnings(v int64) []string {
	var warnings []string
	for b := uint64(v); b != 0; b &= b - 1 {
		bit := bits.TrailingZeros64(b)
		if bit < len(nvmeCriticalWarningBits) {
			warnings = append(warnings, nvmeCriticalWarningBits[bit])
		} else {
			warnings = append(warnings, fmt.Sprintf("NVMe critical warning bit %d", bit))
		}
	}
	return warnings
}

func media(r *disks.Reading) any {
	switch {
	case r.RotationRate != nil && *r.RotationRate > 0:
		return "HDD"
	case r.RotationRate != nil, r.Protocol == "NVMe":
		return "SSD"
	default:
		return nil
	}
}

// rotationRate leaves solid-state devices, which report 0, blank.
func rotationRate(v *int64) any {
	if v == nil || *v <= 0 {
		return nil
	}
	return *v
}

func health(passed *bool) any {
	switch {
	case passed == nil:
		return nil
	case *passed:
		return "Passed"
	default:
		return "Failed"
	}
}

func timestamp(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}
