// SPDX-License-Identifier: GPL-3.0-or-later

package crdbfunc

import "github.com/netdata/netdata/go/plugins/pkg/funcapi"

const runningQueriesMethodID = "running-queries"

const runningQueriesSQL = `
SELECT %s
FROM [SHOW CLUSTER STATEMENTS] AS s
ORDER BY %s DESC NULLS LAST
LIMIT $1`

func runningQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             runningQueriesMethodID,
		Name:           "Running Queries",
		UpdateEvery:    10,
		Help:           "Currently running SQL statements from SHOW CLUSTER STATEMENTS. WARNING: Query text may contain unmasked literals (potential PII).",
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(runningQueriesColumns)},
	}
}

var runningQueriesColumns = []queryColumn{
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "queryId",
			Tooltip:   "Query ID",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			UniqueKey: true,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		SelectExpr: "s.query_id::STRING",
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
		SelectExpr: "s.query",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "user",
			Tooltip:   "User",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		SelectExpr: "s.user_name",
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
		},
		SelectExpr: "s.application_name",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "clientAddress",
			Tooltip:   "Client Address",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		SelectExpr: "s.client_address",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "nodeId",
			Tooltip:   "Node ID",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		SelectExpr: "s.node_id::STRING",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "sessionId",
			Tooltip:   "Session ID",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		SelectExpr: "s.session_id::STRING",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "phase",
			Tooltip:   "Phase",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		SelectExpr: "s.phase",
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
		SelectExpr: "s.distributed::STRING",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "startTime",
			Tooltip:   "Start Time",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummaryMax,
		},
		SelectExpr: "TO_CHAR(s.start, 'YYYY-MM-DD\"T\"HH24:MI:SS.FF3')",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "elapsedMs",
			Tooltip:       "Elapsed",
			Type:          funcapi.FieldTypeDuration,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Visualization: funcapi.FieldVisualBar,
			Transform:     funcapi.FieldTransformDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMax,
		},
		SelectExpr:  "EXTRACT(EPOCH FROM (clock_timestamp() - s.start)) * 1000",
		sortOpt:     true,
		defaultSort: true,
		sortLbl:     "Running queries by Elapsed Time",
	},
}
