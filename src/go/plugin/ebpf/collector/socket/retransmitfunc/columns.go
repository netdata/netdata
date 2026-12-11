// SPDX-License-Identifier: GPL-3.0-or-later

package retransmitfunc

import (
	"maps"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

var columns = tableColumns()

type rangeBounds struct {
	port, latest, window, lastAffected float64
}

func (b rangeBounds) columns() map[string]any {
	// Responses may be encoded concurrently. Only range columns need a private copy.
	result := maps.Clone(columns)
	for key, upper := range map[string]float64{
		"port": b.port, "latest_segments": b.latest, "window_segments": b.window, "last_affected": b.lastAffected,
	} {
		column := maps.Clone(columns[key].(map[string]any))
		column["max"] = upper
		result[key] = column
	}
	return result
}

func tableColumns() map[string]any {
	type field struct {
		id, title string
		typ       funcapi.FieldType
		filter    funcapi.FieldFilter
	}
	fields := []field{
		{"workload", "Connecting workload", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"cgroup_id", "Connecting cgroup ID", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"netns", "Socket network namespace cookie", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"family", "Address family", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"destination", "Observed peer IP", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"port", "Observed peer port", funcapi.FieldTypeInteger, funcapi.FieldFilterRange},
		{"latest_segments", "Retransmitted segments in latest interval", funcapi.FieldTypeInteger, funcapi.FieldFilterRange},
		{"window_segments", "Retransmitted segments in window", funcapi.FieldTypeInteger, funcapi.FieldFilterRange},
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
		case "latest_segments", "window_segments":
			column.Summary = funcapi.FieldSummarySum
			column.Sort = funcapi.FieldSortDescending
		case "last_affected":
			column.Sort = funcapi.FieldSortDescending
			column.Summary = funcapi.FieldSummaryMax
			column.ValueOptions.Transform = funcapi.FieldTransformDatetimeUsec
		}
		result[field.id] = column.BuildColumn()
	}
	return result
}
