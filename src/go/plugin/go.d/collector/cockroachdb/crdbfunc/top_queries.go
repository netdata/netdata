// SPDX-License-Identifier: GPL-3.0-or-later

package crdbfunc

import "github.com/netdata/netdata/go/plugins/pkg/funcapi"

const topQueriesMethodID = "top-queries"

const topQueriesSQL = `
SELECT %s
FROM crdb_internal.cluster_statement_statistics AS s
WHERE s.metadata->>'query' IS NOT NULL
ORDER BY %s DESC NULLS LAST
LIMIT $1`

const topQueriesHelp = "Top SQL statements from crdb_internal.cluster_statement_statistics, with literals shown as `_`. " +
	"CockroachDB flushes these statistics every 10 minutes by default, so they cover only the time since the last flush."

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             topQueriesMethodID,
		Name:           "Top Queries",
		UpdateEvery:    10,
		Help:           topQueriesHelp,
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(topQueriesColumns)},
	}
}

func newFuncTopQueries(db *lazyDB, cfg FunctionsConfig) *queryTable {
	return &queryTable{
		db:       db,
		function: topQueriesFunctionConfig(),
		columns:  topQueriesColumns,
		sql:      topQueriesSQL,
		disabled: cfg.TopQueries.Disabled,
		timeout:  cfg.TopQueries.timeoutOr(cfg.Timeout),
		limit:    cfg.TopQueries.rowLimit(),
	}
}

var topQueriesColumns = []queryColumn{
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "fingerprintId",
			Tooltip:   "Fingerprint ID",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			UniqueKey: true,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		sqlExpr: "s.fingerprint_id::STRING",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "query",
			Tooltip:   "Query",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  false,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformSQL,
			Sticky:    true,
			FullWidth: true,
			Wrap:      true,
		},
		sqlExpr: "s.metadata->>'query'",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "database",
			Tooltip:   "Database",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			GroupBy: &funcapi.GroupByOptions{
				IsDefault: true,
			},
		},
		sqlExpr: "s.metadata->>'db'",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "application",
			Tooltip:   "Application",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			GroupBy:   &funcapi.GroupByOptions{},
		},
		sqlExpr: "s.app_name",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "statementType",
			Tooltip:   "Statement Type",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			GroupBy:   &funcapi.GroupByOptions{},
		},
		// The field is stmtTyp before CockroachDB 22.2. Its values are TypeDDL, TypeDML, TypeDCL and TypeTCL.
		sqlExpr: "pg_catalog.regexp_replace(COALESCE(s.metadata->>'stmtType', s.metadata->>'stmtTyp'), '^Type', '')",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "distributed",
			Tooltip:   "Distributed",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		sqlExpr: "s.metadata->>'distsql'",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "fullScan",
			Tooltip:   "Full Scan",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		sqlExpr: "s.metadata->>'fullScan'",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "implicitTxn",
			Tooltip:   "Implicit Txn",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		sqlExpr: "s.metadata->>'implicitTxn'",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "vectorized",
			Tooltip:   "Vectorized",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		sqlExpr: "s.metadata->>'vec'",
	},

	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "executions",
			Tooltip:   "Executions",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group:     "Calls",
				Title:     "Executions",
				IsDefault: true,
			},
		},
		sqlExpr: "COALESCE((s.statistics->'statistics'->>'cnt')::INT8, 0)",
		sortOpt: true,
		sortLbl: "Top queries by Executions",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "totalTime",
			Tooltip:       "Total Time",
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
				Title:     "Execution Time",
				IsDefault: true,
			},
		},
		sqlExpr:     "COALESCE((s.statistics->'statistics'->'svcLat'->>'mean')::FLOAT8, 0) * COALESCE((s.statistics->'statistics'->>'cnt')::FLOAT8, 0) * 1000",
		sortOpt:     true,
		defaultSort: true,
		sortLbl:     "Top queries by Total Time",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "meanTime",
			Tooltip:       "Mean Time",
			Type:          funcapi.FieldTypeDuration,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Visualization: funcapi.FieldVisualBar,
			Transform:     funcapi.FieldTransformDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMean,
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
		},
		sqlExpr: "COALESCE((s.statistics->'statistics'->'svcLat'->>'mean')::FLOAT8, 0) * 1000",
		sortOpt: true,
		sortLbl: "Top queries by Mean Time",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "runTime",
			Tooltip:       "Run Time",
			Type:          funcapi.FieldTypeDuration,
			Visible:       false,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Visualization: funcapi.FieldVisualBar,
			Transform:     funcapi.FieldTransformDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMean,
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
		},
		sqlExpr: "COALESCE((s.statistics->'statistics'->'runLat'->>'mean')::FLOAT8, 0) * 1000",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "planTime",
			Tooltip:       "Plan Time",
			Type:          funcapi.FieldTypeDuration,
			Visible:       false,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Visualization: funcapi.FieldVisualBar,
			Transform:     funcapi.FieldTransformDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMean,
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
		},
		sqlExpr: "COALESCE((s.statistics->'statistics'->'planLat'->>'mean')::FLOAT8, 0) * 1000",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "parseTime",
			Tooltip:       "Parse Time",
			Type:          funcapi.FieldTypeDuration,
			Visible:       false,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Visualization: funcapi.FieldVisualBar,
			Transform:     funcapi.FieldTransformDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMean,
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
		},
		sqlExpr: "COALESCE((s.statistics->'statistics'->'parseLat'->>'mean')::FLOAT8, 0) * 1000",
	},

	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "rowsRead",
			Tooltip:   "Rows Read",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group: "Rows",
				Title: "Rows",
			},
		},
		sqlExpr: "CAST(pg_catalog.round(COALESCE((s.statistics->'statistics'->'rowsRead'->>'mean')::FLOAT8, 0) * COALESCE((s.statistics->'statistics'->>'cnt')::FLOAT8, 0)) AS INT8)",
		sortOpt: true,
		sortLbl: "Top queries by Rows Read",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "rowsWritten",
			Tooltip:   "Rows Written",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group: "Rows",
				Title: "Rows",
			},
		},
		sqlExpr: "CAST(pg_catalog.round(COALESCE((s.statistics->'statistics'->'rowsWritten'->>'mean')::FLOAT8, 0) * COALESCE((s.statistics->'statistics'->>'cnt')::FLOAT8, 0)) AS INT8)",
		sortOpt: true,
		sortLbl: "Top queries by Rows Written",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "rowsReturned",
			Tooltip:   "Rows Returned",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group: "Rows",
				Title: "Rows",
			},
		},
		sqlExpr: "CAST(pg_catalog.round(COALESCE((s.statistics->'statistics'->'numRows'->>'mean')::FLOAT8, 0) * COALESCE((s.statistics->'statistics'->>'cnt')::FLOAT8, 0)) AS INT8)",
		sortOpt: true,
		sortLbl: "Top queries by Rows Returned",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "bytesRead",
			Tooltip:   "Bytes Read",
			Type:      funcapi.FieldTypeInteger,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group: "Bytes",
				Title: "Bytes",
			},
		},
		sqlExpr: "CAST(pg_catalog.round(COALESCE((s.statistics->'statistics'->'bytesRead'->>'mean')::FLOAT8, 0) * COALESCE((s.statistics->'statistics'->>'cnt')::FLOAT8, 0)) AS INT8)",
		sortOpt: true,
		sortLbl: "Top queries by Bytes Read",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "maxRetries",
			Tooltip:   "Max Retries",
			Type:      funcapi.FieldTypeInteger,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummaryMax,
			Chart: &funcapi.ChartOptions{
				Group: "Retries",
				Title: "Retries",
			},
		},
		sqlExpr: "COALESCE((s.statistics->'statistics'->>'maxRetries')::INT8, 0)",
	},
}
