// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearchfunc

import "github.com/netdata/netdata/go/plugins/pkg/funcapi"

type topQueriesColumn struct {
	funcapi.ColumnMeta
	sortOpt     bool   // whether this column appears as a sort option
	sortLbl     string // label for sort option dropdown
	defaultSort bool   // default sort column
}

// funcapi.SortableColumn interface implementation for topQueriesColumn.
func (c topQueriesColumn) IsSortOption() bool  { return c.sortOpt }
func (c topQueriesColumn) SortLabel() string   { return c.sortLbl }
func (c topQueriesColumn) IsDefaultSort() bool { return c.defaultSort }
func (c topQueriesColumn) ColumnName() string  { return c.Name }
func (c topQueriesColumn) SortColumn() string  { return "" }

func topQueriesColumnSet() funcapi.ColumnSet[topQueriesColumn] {
	return funcapi.Columns(topQueriesColumns, func(c topQueriesColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

// topQueriesColumns are the table columns, in display order. topQueriesRow.cell fills them.
var topQueriesColumns = []topQueriesColumn{
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "taskId",
		Tooltip:       "Task ID",
		Type:          funcapi.FieldTypeString,
		Visible:       false,
		Sortable:      true,
		Filter:        funcapi.FieldFilterMultiselect,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformText,
		UniqueKey:     true,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryCount,
	}, sortOpt: true, sortLbl: "Top queries by Task ID"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "node",
		Tooltip:       "Node ID",
		Type:          funcapi.FieldTypeString,
		Visible:       true,
		Sortable:      false,
		Filter:        funcapi.FieldFilterMultiselect,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformText,
		GroupBy:       &funcapi.GroupByOptions{},
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "nodeName",
		Tooltip:       "Node Name",
		Type:          funcapi.FieldTypeString,
		Visible:       true,
		Sortable:      false,
		Filter:        funcapi.FieldFilterMultiselect,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformText,
		GroupBy: &funcapi.GroupByOptions{
			IsDefault: true,
		},
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "action",
		Tooltip:       "Action",
		Type:          funcapi.FieldTypeString,
		Visible:       true,
		Sortable:      false,
		Filter:        funcapi.FieldFilterMultiselect,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformText,
		GroupBy:       &funcapi.GroupByOptions{},
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "type",
		Tooltip:       "Type",
		Type:          funcapi.FieldTypeString,
		Visible:       false,
		Sortable:      false,
		Filter:        funcapi.FieldFilterMultiselect,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformText,
		GroupBy:       &funcapi.GroupByOptions{},
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "description",
		Tooltip:       "Description",
		Type:          funcapi.FieldTypeString,
		Visible:       true,
		Sortable:      false,
		Filter:        funcapi.FieldFilterMultiselect,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformText,
		Sticky:        true,
		FullWidth:     true,
		Wrap:          true,
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "startTime",
		Tooltip:       "Start Time",
		Type:          funcapi.FieldTypeTimestamp,
		Visible:       true,
		Sortable:      true,
		Filter:        funcapi.FieldFilterRange,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformDatetime,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMax,
	}, sortOpt: true, sortLbl: "Top queries by Start Time"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "runningTime",
		Tooltip:       "Running Time",
		Type:          funcapi.FieldTypeDuration,
		Visible:       true,
		Sortable:      true,
		Filter:        funcapi.FieldFilterRange,
		Visualization: funcapi.FieldVisualBar,
		Transform:     funcapi.FieldTransformDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummarySum,
		Chart: &funcapi.ChartOptions{
			Group:     "RunningTime",
			Title:     "Running Time",
			IsDefault: true,
		},
	}, sortOpt: true, defaultSort: true, sortLbl: "Top queries by Running Time"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "cancellable",
		Tooltip:       "Cancellable",
		Type:          funcapi.FieldTypeBoolean,
		Visible:       false,
		Sortable:      false,
		Filter:        funcapi.FieldFilterMultiselect,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformNone,
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "cancelled",
		Tooltip:       "Cancelled",
		Type:          funcapi.FieldTypeBoolean,
		Visible:       false,
		Sortable:      false,
		Filter:        funcapi.FieldFilterMultiselect,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformNone,
	}},
}
