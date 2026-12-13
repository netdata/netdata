// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
)

// planRow is a plan node with the costs derived from the whole plan.
type planRow struct {
	*explain.Row
	selfCost  float64 // the node's total cost minus its children's
	costShare float64 // selfCost as a percentage of the plan's highest total cost
}

type planColumn struct {
	funcapi.ColumnMeta
	estimate bool // shown only for plans with cost estimates
	value    func(r planRow) any
}

// Plan column keys, which the dashboard shows as headers.
const (
	planColOrder    = "Order"
	planColParent   = "Parent"
	planColCostPct  = "Cost %"
	maxCostShare    = 100.0
	planDecimalCost = 2
)

// planColumns are the columns of a plan response. Order keeps the plan's top-down order.
var planColumns = []planColumn{
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      planColOrder,
		Tooltip:   "Position of the node in the plan, top first",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		UniqueKey: true,
	}, value: func(r planRow) any { return r.ID }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name: "Node",
		Tooltip: "The plan node as EXPLAIN names it, nested under the node it feeds. The first node of a subplan " +
			"starts with the subplan's name, such as CTE or InitPlan.",
		Type:       funcapi.FieldTypeString,
		Transform:  funcapi.FieldTransformNone,
		Sort:       funcapi.FieldSortAscending,
		Sortable:   false,
		Visible:    true,
		Summary:    funcapi.FieldSummaryCount,
		Filter:     funcapi.FieldFilterNone,
		Sticky:     true,
		FullWidth:  true,
		Wrap:       true, // a scan names its index and relation, which can be long
		TreeParent: planColParent,
	}, value: func(r planRow) any { return r.Node }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name: planColCostPct,
		Tooltip: "The share of the plan's estimated cost this node adds by itself: its Self Cost divided by the " +
			"highest total cost in the plan. Start with the largest.",
		Type:          funcapi.FieldTypeFloat,
		Units:         "%",
		Visualization: funcapi.FieldVisualBar,
		Transform:     funcapi.FieldTransformNumber,
		DecimalPoints: 1,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Visible:       true,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, estimate: true, value: func(r planRow) any { return estimate(r, r.costShare) }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name: "Self Cost",
		Tooltip: "Estimated cost of this node alone: its total cost minus its children's, in planner cost units. " +
			"A Nested Loop counts its inner side once, so its own cost includes the repeated inner scans.",
		Type:          funcapi.FieldTypeFloat,
		Transform:     funcapi.FieldTransformNumber,
		DecimalPoints: planDecimalCost,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Visible:       true,
		Summary:       funcapi.FieldSummarySum,
		Filter:        funcapi.FieldFilterRange,
	}, estimate: true, value: func(r planRow) any { return estimate(r, r.selfCost) }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "Est. Total Cost",
		Tooltip:       "Estimated cost of this node and every node below it, in planner cost units",
		Type:          funcapi.FieldTypeFloat,
		Transform:     funcapi.FieldTransformNumber,
		DecimalPoints: planDecimalCost,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Visible:       true,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, estimate: true, value: func(r planRow) any { return estimate(r, r.TotalCost) }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "Est. Rows",
		Tooltip:   "Rows PostgreSQL estimates the node returns each time it runs",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Sortable:  true,
		Visible:   true,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, estimate: true, value: func(r planRow) any { return estimate(r, r.PlanRows) }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "Conditions",
		Tooltip:   "The conditions that decide which rows the node returns: index, join and filter conditions",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  false,
		Visible:   true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		Wrap:      true,
	}, value: func(r planRow) any { return r.Conditions }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "Relation",
		Tooltip:   "The table the node reads or changes",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r planRow) any { return r.Relation }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "Index",
		Tooltip:   "The index the node uses",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r planRow) any { return r.Index }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "Node Type",
		Tooltip:   "The PostgreSQL node type, without scan direction or parallel mode",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r planRow) any { return r.NodeType }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "Est. Startup Cost",
		Tooltip:       "Estimated cost before the node returns its first row, in planner cost units",
		Type:          funcapi.FieldTypeFloat,
		Transform:     funcapi.FieldTransformNumber,
		DecimalPoints: planDecimalCost,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Visible:       false,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, estimate: true, value: func(r planRow) any { return estimate(r, r.StartupCost) }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "Est. Width",
		Tooltip:   "Estimated average width of the rows the node returns",
		Type:      funcapi.FieldTypeInteger,
		Units:     "bytes",
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, estimate: true, value: func(r planRow) any { return estimate(r, r.Width) }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name: "Details",
		Tooltip: "Other node properties, such as sort and group keys, and for recorded plans with measurements the " +
			"measured time and rows",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  false,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		Wrap:      true,
	}, value: func(r planRow) any { return r.Details }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "Output",
		Tooltip:   "The columns the node returns",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  false,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		Wrap:      true,
	}, value: func(r planRow) any { return r.Output }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "Depth",
		Tooltip:   "How many nodes the node is below the top one",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, value: func(r planRow) any { return r.Depth }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      planColParent,
		Tooltip:   "The Order of the node this node feeds",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
	}, value: func(r planRow) any {
		if r.Parent == 0 {
			return nil
		}
		return r.Parent
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "Relationship",
		Tooltip:   "How the node feeds its parent: Outer, Inner or Member, or the name of the subplan it starts",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r planRow) any { return r.Relationship }},
}

// estimate returns an estimate column's value, or nil when the node has none: recorded plans can lack costs.
func estimate[T any](r planRow, value T) any {
	if !r.Estimated {
		return nil
	}
	return value
}

// planTableResponse shows plan rows as a table, one row per plan node. A plan without cost estimates has no estimate
// columns.
func planTableResponse(help string, rows []explain.Row) *funcapi.FunctionResponse {
	columns := planTableColumns(rows)
	built := funcapi.Columns(columns, func(c planColumn) funcapi.ColumnMeta { return c.ColumnMeta }).BuildColumns()
	if share, ok := built[planColCostPct].(map[string]any); ok {
		share["max"] = maxCostShare // a bar needs a fixed scale
	}
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              help,
		Columns:           built,
		Data:              planData(columns, planRows(rows)),
		DefaultSortColumn: planColOrder,
	}
}

// planTableColumns returns the columns for the plan rows: without the estimate columns when no node has estimates.
func planTableColumns(rows []explain.Row) []planColumn {
	if slices.ContainsFunc(rows, func(r explain.Row) bool { return r.Estimated }) {
		return planColumns
	}
	return slices.DeleteFunc(slices.Clone(planColumns), func(c planColumn) bool { return c.estimate })
}

// planRows derives each node's own cost, as plan visualizers do: the node's total cost minus its children's total
// costs, never below zero, and its share of the plan's highest total cost. The top node is not always the highest: a
// Limit costs less than its input.
func planRows(rows []explain.Row) []planRow {
	children := make(map[int]float64)
	var highest float64
	for _, r := range rows {
		if !r.Estimated {
			continue
		}
		children[r.Parent] += r.TotalCost
		highest = max(highest, r.TotalCost)
	}
	out := make([]planRow, len(rows))
	for i := range rows {
		r := planRow{Row: &rows[i]}
		if r.Estimated {
			r.selfCost = max(0, r.TotalCost-children[r.ID])
			if highest > 0 {
				r.costShare = 100 * r.selfCost / highest
			}
		}
		out[i] = r
	}
	return out
}

// planData returns the rows as the response data, one []any per row in column order.
func planData(columns []planColumn, rows []planRow) [][]any {
	data := make([][]any, 0, len(rows))
	for _, r := range rows {
		row := make([]any, len(columns))
		for j, col := range columns {
			row[j] = col.value(r)
		}
		data = append(data, row)
	}
	return data
}
