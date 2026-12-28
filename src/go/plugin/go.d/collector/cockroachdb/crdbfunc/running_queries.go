// SPDX-License-Identifier: GPL-3.0-or-later

package crdbfunc

import "github.com/netdata/netdata/go/plugins/pkg/funcapi"

const runningQueriesMethodID = "running-queries"

// The queries name functions with their schema. Without it, the search_path decides whose function runs, and the owner of
// the database could run their own with the rights of the monitoring user.
const runningQueriesSQL = `
SELECT %s
FROM [SHOW CLUSTER STATEMENTS] AS s
ORDER BY %s DESC NULLS LAST
LIMIT $1`

const runningQueriesHelp = "Currently running SQL statements from SHOW CLUSTER STATEMENTS. " +
	"WARNING: Query text may contain unmasked literals (potential PII)."

func runningQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             runningQueriesMethodID,
		Name:           "Running Queries",
		UpdateEvery:    10,
		Help:           runningQueriesHelp,
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(runningQueriesColumns)},
	}
}

func newFuncRunningQueries(db *lazyDB, cfg FunctionsConfig) *queryTable {
	return &queryTable{
		db:       db,
		function: runningQueriesFunctionConfig(),
		columns:  runningQueriesColumns,
		sql:      runningQueriesSQL,
		disabled: cfg.RunningQueries.Disabled,
		timeout:  cfg.RunningQueries.timeoutOr(cfg.Timeout),
		limit:    cfg.RunningQueries.rowLimit(),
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
		sqlExpr: "s.query_id::STRING",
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
		sqlExpr: "s.query",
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
		sqlExpr: "s.user_name",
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
		sqlExpr: "s.application_name",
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
		sqlExpr: "s.client_address",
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
		sqlExpr: "s.node_id::STRING",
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
		sqlExpr: "s.session_id::STRING",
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
		sqlExpr: "s.phase",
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
		sqlExpr: "s.distributed::STRING",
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
		sqlExpr: "pg_catalog.to_char(s.start, 'YYYY-MM-DD\"T\"HH24:MI:SS.FF3')",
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
		sqlExpr:     "EXTRACT(EPOCH FROM (pg_catalog.clock_timestamp() - s.start)) * 1000",
		sortOpt:     true,
		defaultSort: true,
		sortLbl:     "Running queries by Elapsed Time",
	},
}
