// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

type planColumn struct {
	funcapi.ColumnMeta
	value func(r *planRow) any
}

// planColumns are the columns of a plan response; rowId keeps the psql order.
var planColumns = []planColumn{
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "rowId",
		Tooltip:   "Row ID",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		UniqueKey: true,
	}, value: func(r *planRow) any { return r.id }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "node",
		Tooltip:   "Node",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  false,
		Visible:   true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		Sticky:    true,
		FullWidth: true,
	}, value: func(r *planRow) any { return r.node }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "nodeType",
		Tooltip:   "Node Type",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r *planRow) any { return r.nodeType }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "relation",
		Tooltip:   "Relation",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r *planRow) any { return r.relation }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "index",
		Tooltip:   "Index",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r *planRow) any { return r.index }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "startupCost",
		Tooltip:       "Startup Cost",
		Type:          funcapi.FieldTypeFloat,
		Transform:     funcapi.FieldTransformNumber,
		DecimalPoints: 2,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Visible:       false,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.startupCost }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "totalCost",
		Tooltip:       "Total Cost",
		Type:          funcapi.FieldTypeFloat,
		Transform:     funcapi.FieldTransformNumber,
		DecimalPoints: 2,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Visible:       true,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.totalCost }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "rows",
		Tooltip:   "Rows",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Sortable:  true,
		Visible:   true,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.rows }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "width",
		Tooltip:   "Width",
		Type:      funcapi.FieldTypeInteger,
		Units:     "bytes",
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.width }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "conditions",
		Tooltip:   "Conditions",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  false,
		Visible:   true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		Wrap:      true,
	}, value: func(r *planRow) any { return r.conditions }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "details",
		Tooltip:   "Details",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  false,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		Wrap:      true,
	}, value: func(r *planRow) any { return r.details }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "output",
		Tooltip:   "Output",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  false,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		Wrap:      true,
	}, value: func(r *planRow) any { return r.output }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "depth",
		Tooltip:   "Depth",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.depth }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "parent",
		Tooltip:   "Parent",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
	}, value: func(r *planRow) any {
		if r.parent == 0 {
			return nil
		}
		return r.parent
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "relationship",
		Tooltip:   "Relationship",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r *planRow) any { return r.relationship }},
}

func planColumnSet() funcapi.ColumnSet[planColumn] {
	return funcapi.Columns(planColumns, func(c planColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

// planData returns the rows as the response data, one []any per row in planColumns order.
func planData(rows []planRow) [][]any {
	data := make([][]any, 0, len(rows))
	for i := range rows {
		row := make([]any, len(planColumns))
		for j, col := range planColumns {
			row[j] = col.value(&rows[i])
		}
		data = append(data, row)
	}
	return data
}
