// SPDX-License-Identifier: GPL-3.0-or-later

package failuresfunc

import (
	"maps"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

var columns = tableColumns()

type rangeBounds struct {
	port, count, firstSeen, lastSeen float64
}

func (b rangeBounds) columns() map[string]any {
	// Responses may be encoded concurrently. Only range columns need a private copy.
	result := maps.Clone(columns)
	for key, upper := range map[string]float64{
		"port": b.port, "count": b.count, "first_seen": b.firstSeen, "last_seen": b.lastSeen,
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
		{"workload", "Initiating workload", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"cgroup_id", "Initiating cgroup ID", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"netns", "Socket network namespace ID", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"family", "Observed address family", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"destination", "Observed destination IP", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"port", "Observed destination port", funcapi.FieldTypeInteger, funcapi.FieldFilterRange},
		{"outcome", "Connection outcome", funcapi.FieldTypeString, funcapi.FieldFilterMultiselect},
		{"count", "Unsuccessful completions in the observation window", funcapi.FieldTypeInteger, funcapi.FieldFilterRange},
		{"first_seen", "First completion", funcapi.FieldTypeTimestamp, funcapi.FieldFilterRange},
		{"last_seen", "Last completion", funcapi.FieldTypeTimestamp, funcapi.FieldFilterRange},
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
		case "count":
			column.Summary = funcapi.FieldSummarySum
			column.Sort = funcapi.FieldSortDescending
		case "first_seen":
			column.Summary = funcapi.FieldSummaryMin
			column.ValueOptions.Transform = funcapi.FieldTransformDatetime
		case "last_seen":
			column.Summary = funcapi.FieldSummaryMax
			column.Sort = funcapi.FieldSortDescending
			column.ValueOptions.Transform = funcapi.FieldTransformDatetime
		}
		result[field.id] = column.BuildColumn()
	}
	return result
}
