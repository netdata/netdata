// SPDX-License-Identifier: GPL-3.0-or-later

package clickhousefunc

import "github.com/netdata/netdata/go/plugins/pkg/funcapi"

type topQueriesColumn struct {
	funcapi.ColumnMeta

	logColumn  string // the column of system.query_log that selectExpr reads, empty if none
	selectExpr string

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

func topQueriesColumnSet(columns []topQueriesColumn) funcapi.ColumnSet[topQueriesColumn] {
	return funcapi.Columns(columns, func(c topQueriesColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

// supportedColumns returns the columns that a system.query_log with the given columns has the data for.
func supportedColumns(logColumns map[string]bool) []topQueriesColumn {
	var columns []topQueriesColumn
	for _, col := range topQueriesColumns {
		if col.logColumn == "" || logColumns[col.logColumn] {
			columns = append(columns, col)
		}
	}
	return columns
}

var topQueriesColumns = []topQueriesColumn{
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "queryId",
			Tooltip:   "Query ID",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			Filter:    funcapi.FieldFilterMultiselect,
			UniqueKey: true,
			Sortable:  true,
		},
		logColumn:  "normalized_query_hash",
		selectExpr: "toString(normalized_query_hash)",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "query",
			Tooltip:   "Query",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Transform: funcapi.FieldTransformSQL,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			Filter:    funcapi.FieldFilterMultiselect,
			Sticky:    true,
			FullWidth: true,
			Sortable:  true,
		},
		logColumn:  "query",
		selectExpr: "any(query)",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:    "database",
			Tooltip: "Database",
			Type:    funcapi.FieldTypeString,
			Visible: true,
			Sort:    funcapi.FieldSortAscending,
			Summary: funcapi.FieldSummaryCount,
			Filter:  funcapi.FieldFilterMultiselect,
			GroupBy: &funcapi.GroupByOptions{
				IsDefault: true,
			},
			Sortable: true,
		},
		logColumn:  "current_database",
		selectExpr: "any(current_database)",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:     "user",
			Tooltip:  "User",
			Type:     funcapi.FieldTypeString,
			Visible:  true,
			Sort:     funcapi.FieldSortAscending,
			Summary:  funcapi.FieldSummaryCount,
			Filter:   funcapi.FieldFilterMultiselect,
			GroupBy:  &funcapi.GroupByOptions{},
			Sortable: true,
		},
		logColumn:  "user",
		selectExpr: "any(user)",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "calls",
			Tooltip:   "Calls",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Filter:    funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group:     "Calls",
				Title:     "Number of Calls",
				IsDefault: true,
			},
			Sortable: true,
		},
		selectExpr: "count()",
		sortOpt:    true,
		sortLbl:    "Top queries by Number of Calls",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "totalTime",
			Tooltip:       "Total Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			Visible:       true,
			Transform:     funcapi.FieldTransformDuration,
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummarySum,
			Filter:        funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group:     "Time",
				Title:     "Execution Time",
				IsDefault: true,
			},
			Sortable: true,
		},
		logColumn:   "query_duration_ms",
		selectExpr:  "sum(query_duration_ms)",
		sortOpt:     true,
		defaultSort: true,
		sortLbl:     "Top queries by Total Execution Time",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "avgTime",
			Tooltip:       "Avg Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			Visible:       true,
			Transform:     funcapi.FieldTransformDuration,
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMean,
			Filter:        funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
			Sortable: true,
		},
		logColumn:  "query_duration_ms",
		selectExpr: "avg(query_duration_ms)",
		sortOpt:    true,
		sortLbl:    "Top queries by Average Execution Time",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "minTime",
			Tooltip:       "Min Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			Visible:       false,
			Transform:     funcapi.FieldTransformDuration,
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMin,
			Filter:        funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
			Sortable: true,
		},
		logColumn:  "query_duration_ms",
		selectExpr: "min(query_duration_ms)",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "maxTime",
			Tooltip:       "Max Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			Visible:       false,
			Transform:     funcapi.FieldTransformDuration,
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMax,
			Filter:        funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
			Sortable: true,
		},
		logColumn:  "query_duration_ms",
		selectExpr: "max(query_duration_ms)",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "readRows",
			Tooltip:   "Read Rows",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Filter:    funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Rows",
				Title: "Rows",
			},
			Sortable: true,
		},
		logColumn:  "read_rows",
		selectExpr: "sum(read_rows)",
		sortOpt:    true,
		sortLbl:    "Top queries by Rows Read",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "readBytes",
			Tooltip:   "Read Bytes",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Filter:    funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Bytes",
				Title: "Bytes",
			},
			Sortable: true,
		},
		logColumn:  "read_bytes",
		selectExpr: "sum(read_bytes)",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "writtenRows",
			Tooltip:   "Written Rows",
			Type:      funcapi.FieldTypeInteger,
			Visible:   false,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Filter:    funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Rows",
				Title: "Rows",
			},
			Sortable: true,
		},
		logColumn:  "written_rows",
		selectExpr: "sum(written_rows)",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "writtenBytes",
			Tooltip:   "Written Bytes",
			Type:      funcapi.FieldTypeInteger,
			Visible:   false,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Filter:    funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Bytes",
				Title: "Bytes",
			},
			Sortable: true,
		},
		logColumn:  "written_bytes",
		selectExpr: "sum(written_bytes)",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "resultRows",
			Tooltip:   "Result Rows",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Filter:    funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Rows",
				Title: "Rows",
			},
			Sortable: true,
		},
		logColumn:  "result_rows",
		selectExpr: "sum(result_rows)",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "resultBytes",
			Tooltip:   "Result Bytes",
			Type:      funcapi.FieldTypeInteger,
			Visible:   false,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Filter:    funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Bytes",
				Title: "Bytes",
			},
			Sortable: true,
		},
		logColumn:  "result_bytes",
		selectExpr: "sum(result_bytes)",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "memoryUsage",
			Tooltip:       "Max Memory",
			Type:          funcapi.FieldTypeFloat,
			Visible:       false,
			Transform:     funcapi.FieldTransformNumber,
			DecimalPoints: 0,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMax,
			Filter:        funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Memory",
				Title: "Memory",
			},
			Sortable: true,
		},
		logColumn:  "memory_usage",
		selectExpr: "max(memory_usage)",
	},
}
