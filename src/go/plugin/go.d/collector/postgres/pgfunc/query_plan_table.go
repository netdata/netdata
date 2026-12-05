// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
)

type planColumn struct {
	funcapi.ColumnMeta
	value func(r *explain.Row) any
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
	}, value: func(r *explain.Row) any { return r.ID }},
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
	}, value: func(r *explain.Row) any { return r.Node }},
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
	}, value: func(r *explain.Row) any { return r.NodeType }},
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
	}, value: func(r *explain.Row) any { return r.Relation }},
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
	}, value: func(r *explain.Row) any { return r.Index }},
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
	}, value: func(r *explain.Row) any { return estimate(r, r.StartupCost) }},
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
	}, value: func(r *explain.Row) any { return estimate(r, r.TotalCost) }},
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
	}, value: func(r *explain.Row) any { return estimate(r, r.PlanRows) }},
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
	}, value: func(r *explain.Row) any { return estimate(r, r.Width) }},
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
	}, value: func(r *explain.Row) any { return r.Conditions }},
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
	}, value: func(r *explain.Row) any { return r.Details }},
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
	}, value: func(r *explain.Row) any { return r.Output }},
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
	}, value: func(r *explain.Row) any { return r.Depth }},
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
	}, value: func(r *explain.Row) any {
		if r.Parent == 0 {
			return nil
		}
		return r.Parent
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
	}, value: func(r *explain.Row) any { return r.Relationship }},
}

// estimate returns an estimate column's value, or nil when the node has none: recorded plans can lack costs.
func estimate[T any](r *explain.Row, value T) any {
	if !r.Estimated {
		return nil
	}
	return value
}

// planTableResponse shows plan rows as a table, one row per plan node.
func planTableResponse(help string, rows []explain.Row) *funcapi.FunctionResponse {
	cs := funcapi.Columns(planColumns, func(c planColumn) funcapi.ColumnMeta { return c.ColumnMeta })
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              help,
		Columns:           cs.BuildColumns(),
		Data:              planData(rows),
		DefaultSortColumn: "rowId",
	}
}

// planData returns the rows as the response data, one []any per row in planColumns order.
func planData(rows []explain.Row) [][]any {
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
