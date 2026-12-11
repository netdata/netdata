// SPDX-License-Identifier: GPL-3.0-or-later

package acceptfunc

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/internal/samplefunc"
)

var columns = tableColumns()

type rangeBounds struct {
	port, latest, window, lastAffected float64
}

func (b rangeBounds) columns() map[string]any {
	return samplefunc.RangeColumns(columns, map[string]float64{
		"port": b.port, "latest_overflows": b.latest, "window_overflows": b.window, "last_affected": b.lastAffected,
	})
}

func tableColumns() map[string]any {
	type field struct {
		id, title string
		typ       funcapi.FieldType
		filter    funcapi.FieldFilter
	}
	fields := []field{
		{"workload", "Listener workload", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"cgroup_id", "Listener cgroup ID", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"netns", "Socket network namespace cookie", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"listener_id", "Listener socket cookie", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"family", "Address family", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"address", "Bound address", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"port", "Bound port", funcapi.FieldTypeInteger, funcapi.FieldFilterRange},
		{"latest_overflows", "Overflows in latest interval", funcapi.FieldTypeInteger, funcapi.FieldFilterRange},
		{"window_overflows", "Overflows in window", funcapi.FieldTypeInteger, funcapi.FieldFilterRange},
		{"last_affected", "Last affected sample end", funcapi.FieldTypeTimestamp, funcapi.FieldFilterRange},
		{"id", "Row ID", funcapi.FieldTypeString, funcapi.FieldFilterNone},
	}
	result := make(map[string]any, len(fields))
	for i, field := range fields {
		column := funcapi.Column{
			Index:     i,
			Name:      field.title,
			Type:      field.typ,
			Filter:    field.filter,
			Visible:   field.id != "id",
			Sortable:  field.id != "id",
			UniqueKey: field.id == "id",
		}
		switch field.id {
		case "latest_overflows", "window_overflows":
			column.Summary = funcapi.FieldSummarySum
			column.Sort = funcapi.FieldSortDescending
		case "last_affected":
			column.Summary = funcapi.FieldSummaryMax
			column.ValueOptions.Transform = funcapi.FieldTransformDatetimeUsec
		}
		result[field.id] = column.BuildColumn()
	}
	return result
}
