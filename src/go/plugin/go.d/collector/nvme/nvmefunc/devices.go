// SPDX-License-Identifier: GPL-3.0-or-later

package nvmefunc

import (
	"math"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// criticalWarningNames names bits 0-5 of the critical warning field, the bits the
// charts and the stock alert use. Later bits are reserved.
var criticalWarningNames = [...]string{
	"available spare",
	"temperature threshold",
	"NVM subsystem reliability",
	"read-only",
	"volatile memory backup failed",
	"persistent memory read-only",
}

const criticalWarningsMask = 1<<len(criticalWarningNames) - 1

type deviceColumn struct {
	funcapi.ColumnMeta
	value func(deviceRow) any
}

// deviceRow is a controller with the time of the collection that read it.
type deviceRow struct {
	Controller
	collectedAt time.Time
}

var deviceColumns = []deviceColumn{
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "Device",
			Tooltip:   "Controller device name",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			Sticky:    true,
			UniqueKey: true,
			Filter:    funcapi.FieldFilterMultiselect,
		},
		value: func(r deviceRow) any { return r.Device },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "Health",
			Tooltip:       "OK, or the critical warnings the controller reports",
			Type:          funcapi.FieldTypeString,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterMultiselect,
			Visualization: funcapi.FieldVisualPill,
		},
		value: func(r deviceRow) any { return healthText(r.Controller) },
	},
	textColumn("Model", "Model number", true, func(c Controller) string { return c.Model }),
	textColumn("Serial", "Serial number", true, func(c Controller) string { return c.Serial }),
	textColumn("Firmware", "Firmware revision", true, func(c Controller) string { return c.Firmware }),
	{
		ColumnMeta: numberMeta("Namespace capacity",
			"Size of the controller's namespaces; space not allocated to a namespace is not counted", "bytes", true),
		value: func(r deviceRow) any { return number(r.NamespaceCapacity) },
	},
	{
		ColumnMeta: numberMeta("Namespaces", "Namespaces listed for the controller", "namespaces", false),
		value:      func(r deviceRow) any { return int64(r.Namespaces) },
	},
	textColumn("Transport", "Controller transport, such as pcie (nvme-cli 2.11 and later)", false,
		func(c Controller) string { return c.Transport }),
	textColumn("Address", "Controller address, such as its PCI address (nvme-cli 2.11 and later)", false,
		func(c Controller) string { return c.Address }),
	healthColumn(numberMeta("Temperature", "Composite temperature", "Celsius", true),
		func(h Health) float64 { return h.Temperature }),
	healthColumn(numberMeta("Used", "Estimated share of the rated endurance used; can exceed 100", "%", true),
		func(h Health) float64 { return h.PercentageUsed }),
	healthColumn(numberMeta("Available spare", "Remaining spare capacity", "%", true),
		func(h Health) float64 { return h.AvailableSpare }),
	healthColumn(numberMeta("Spare threshold", "Available spare below which the controller warns", "%", false),
		func(h Health) float64 { return h.SpareThreshold }),
	healthColumn(numberMeta("Data read", "Data read from the controller over its lifetime", "bytes", false),
		func(h Health) float64 { return h.DataRead }),
	healthColumn(numberMeta("Data written", "Data written to the controller over its lifetime", "bytes", true),
		func(h Health) float64 { return h.DataWritten }),
	healthColumn(durationMeta("Power-on time", "Time powered on over its lifetime", true),
		func(h Health) float64 { return h.PowerOnTime }),
	healthColumn(numberMeta("Power cycles", "Power cycles over its lifetime", "cycles", false),
		func(h Health) float64 { return h.PowerCycles }),
	healthColumn(numberMeta("Unsafe shutdowns", "Power losses without a shutdown notification", "shutdowns", true),
		func(h Health) float64 { return h.UnsafeShutdowns }),
	healthColumn(numberMeta("Media errors", "Unrecovered data integrity errors", "errors", true),
		func(h Health) float64 { return h.MediaErrors }),
	healthColumn(numberMeta("Error log entries", "Entries added to the controller's error log over its lifetime",
		"entries", true),
		func(h Health) float64 { return h.ErrorLogEntries }),
	healthColumn(durationMeta("Warning temp time", "Time above the warning composite temperature threshold", false),
		func(h Health) float64 { return h.WarningTempTime }),
	healthColumn(durationMeta("Critical temp time", "Time above the critical composite temperature threshold", false),
		func(h Health) float64 { return h.CriticalTempTime }),
	textColumn("Health log", "Read, unreadable (nvme smart-log failed) or not read (nvme list failed)", false,
		func(c Controller) string { return string(c.HealthLog) }),
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "Updated",
			Tooltip:   "When the collection that read this row ended",
			Type:      funcapi.FieldTypeTimestamp,
			Sortable:  true,
			Transform: funcapi.FieldTransformDatetime,
		},
		value: func(r deviceRow) any { return r.collectedAt.UnixMilli() },
	},
}

func devicesResponse(s *Snapshot) *funcapi.FunctionResponse {
	columns := funcapi.Columns(deviceColumns, func(c deviceColumn) funcapi.ColumnMeta { return c.ColumnMeta }).
		BuildColumns()
	columns["rowOptions"] = funcapi.Column{
		Index:         len(deviceColumns),
		Name:          "rowOptions",
		Type:          funcapi.FieldTypeNone,
		Visualization: funcapi.FieldVisualRowOptions,
		Filter:        funcapi.FieldFilterNone,
		Dummy:         true,
	}.BuildColumn()

	rows := make([][]any, 0, len(s.Controllers))
	for _, c := range s.Controllers {
		row := make([]any, 0, len(deviceColumns)+1)
		for _, col := range deviceColumns {
			row = append(row, col.value(deviceRow{
				Controller:  c,
				collectedAt: s.CollectedAt,
			}))
		}
		rows = append(rows, append(row, map[string]any{"severity": severity(c)}))
	}

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              devicesHelp(s),
		Columns:           columns,
		Data:              rows,
		DefaultSortColumn: "Device",
	}
}

func devicesHelp(s *Snapshot) string {
	listed := "not yet"
	if !s.ListedAt.IsZero() {
		listed = s.ListedAt.UTC().Format(time.RFC3339)
	}
	return "Identity and health of the NVMe controllers Netdata monitors. Health logs read at " +
		s.CollectedAt.UTC().Format(time.RFC3339) + ", controllers listed at " + listed + "."
}

// healthText is OK, the reported critical warnings, or nil when unknown.
func healthText(c Controller) any {
	warnings, ok := criticalWarnings(c)
	if !ok {
		return nil
	}
	if warnings == 0 {
		return "OK"
	}
	var names []string
	for bit, name := range criticalWarningNames {
		if warnings&(1<<bit) != 0 {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

// severity colors a row by the controller's own verdict, as the stock alert does,
// and flags controllers whose health log was not read.
func severity(c Controller) string {
	if c.HealthLog != HealthLogRead {
		return "warning"
	}
	if warnings, ok := criticalWarnings(c); ok && warnings != 0 {
		return "critical"
	}
	return "normal"
}

func criticalWarnings(c Controller) (uint64, bool) {
	v := c.Health.CriticalWarnings
	if c.HealthLog != HealthLogRead || math.IsNaN(v) || v < 0 {
		return 0, false
	}
	return uint64(v) & criticalWarningsMask, true
}

func healthColumn(meta funcapi.ColumnMeta, value func(Health) float64) deviceColumn {
	return deviceColumn{
		ColumnMeta: meta,
		value: func(r deviceRow) any {
			if r.HealthLog != HealthLogRead {
				return nil
			}
			return number(value(r.Health))
		},
	}
}

func textColumn(name, tooltip string, visible bool, value func(Controller) string) deviceColumn {
	return deviceColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:     name,
			Tooltip:  tooltip,
			Type:     funcapi.FieldTypeString,
			Visible:  visible,
			Sortable: true,
			Filter:   funcapi.FieldFilterMultiselect,
		},
		value: func(r deviceRow) any {
			if v := value(r.Controller); v != "" {
				return v
			}
			return nil
		},
	}
}

func numberMeta(name, tooltip, units string, visible bool) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeInteger,
		Units:     units,
		Visible:   visible,
		Sortable:  true,
		Transform: funcapi.FieldTransformNumber,
		Filter:    funcapi.FieldFilterRange,
	}
}

func durationMeta(name, tooltip string, visible bool) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeDuration,
		Units:     "seconds",
		Visible:   visible,
		Sortable:  true,
		Transform: funcapi.FieldTransformDuration,
		Filter:    funcapi.FieldFilterRange,
	}
}

// number returns a whole value for the table, or nil when it is unknown.
func number(v float64) any {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	if v >= math.MaxInt64 || v <= math.MinInt64 {
		return v
	}
	return int64(v)
}
