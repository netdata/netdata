// SPDX-License-Identifier: GPL-3.0-or-later

package couchbasefunc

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
		Name:          "requestId",
		Tooltip:       "Request ID",
		Type:          funcapi.FieldTypeString,
		Visible:       false,
		Sortable:      true,
		Filter:        funcapi.FieldFilterMultiselect,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformText,
		UniqueKey:     true,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryCount,
	}, sortOpt: true, sortLbl: "Top queries by Request ID"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "requestTime",
		Tooltip:       "Request Time",
		Type:          funcapi.FieldTypeTimestamp,
		Visible:       true,
		Sortable:      true,
		Filter:        funcapi.FieldFilterRange,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformDatetime,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMax,
	}, sortOpt: true, sortLbl: "Top queries by Request Time"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "statement",
		Tooltip:       "Statement",
		Type:          funcapi.FieldTypeString,
		Visible:       true,
		Sortable:      false,
		Filter:        funcapi.FieldFilterMultiselect,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformSQL,
		Sticky:        true,
		FullWidth:     true,
		Wrap:          true,
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "elapsedTime",
		Tooltip:       "Elapsed Time",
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
			Group:     "Time",
			Title:     "Elapsed & Service Time",
			IsDefault: true,
		},
	}, sortOpt: true, defaultSort: true, sortLbl: "Top queries by Elapsed Time"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "serviceTime",
		Tooltip:       "Service Time",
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
			Group: "Time",
			Title: "Elapsed & Service Time",
		},
	}, sortOpt: true, sortLbl: "Top queries by Service Time"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "resultCount",
		Tooltip:       "Result Count",
		Type:          funcapi.FieldTypeInteger,
		Visible:       true,
		Sortable:      true,
		Filter:        funcapi.FieldFilterRange,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummarySum,
		Chart: &funcapi.ChartOptions{
			Group: "Results",
			Title: "Results",
		},
	}, sortOpt: true, sortLbl: "Top queries by Result Count"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "resultSize",
		Tooltip:       "Result Size",
		Type:          funcapi.FieldTypeInteger,
		Visible:       false,
		Sortable:      false,
		Filter:        funcapi.FieldFilterRange,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummarySum,
		Chart: &funcapi.ChartOptions{
			Group: "ResultSize",
			Title: "Result Size",
		},
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "errorCount",
		Tooltip:       "Error Count",
		Type:          funcapi.FieldTypeInteger,
		Visible:       false,
		Sortable:      false,
		Filter:        funcapi.FieldFilterRange,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummarySum,
		Chart: &funcapi.ChartOptions{
			Group: "Errors",
			Title: "Errors & Warnings",
		},
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "warningCount",
		Tooltip:       "Warning Count",
		Type:          funcapi.FieldTypeInteger,
		Visible:       false,
		Sortable:      false,
		Filter:        funcapi.FieldFilterRange,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummarySum,
		Chart: &funcapi.ChartOptions{
			Group: "Errors",
			Title: "Errors & Warnings",
		},
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "user",
		Tooltip:       "User",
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
		Name:          "clientContextID",
		Tooltip:       "Client Context ID",
		Type:          funcapi.FieldTypeString,
		Visible:       false,
		Sortable:      false,
		Filter:        funcapi.FieldFilterMultiselect,
		Visualization: funcapi.FieldVisualValue,
		Transform:     funcapi.FieldTransformText,
	}},
}
