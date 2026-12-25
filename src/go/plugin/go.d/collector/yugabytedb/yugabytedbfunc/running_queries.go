// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const runningQueriesMethodID = "running-queries"

const runningQueriesSQL = `
SELECT %s
FROM pg_catalog.pg_stat_activity s
WHERE s.state IS NULL OR s.state OPERATOR(pg_catalog.<>) 'idle'
ORDER BY %s DESC NULLS LAST
LIMIT $1`

const runningQueriesHelp = "Currently running SQL statements from pg_stat_activity. " +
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

func newFuncRunningQueries(db *lazyDB, cfg QueryConfig, timeout time.Duration) *queryTable {
	return &queryTable{
		db:       db,
		function: runningQueriesFunctionConfig(),
		columns:  runningQueriesColumns,
		sql:      runningQueriesSQL,
		disabled: cfg.Disabled,
		timeout:  cfg.timeoutOr(timeout),
		limit:    cfg.rowLimit(),
	}
}

var runningQueriesColumns = []queryColumn{
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "pid",
			Tooltip:   "PID",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			UniqueKey: true,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		sqlExpr: "s.pid::pg_catalog.text",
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
			Name:      "database",
			Tooltip:   "Database",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		sqlExpr: "s.datname",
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
		sqlExpr: "s.usename",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "state",
			Tooltip:   "State",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		sqlExpr: "s.state",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "waitEventType",
			Tooltip:   "Wait Event Type",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		sqlExpr: "s.wait_event_type",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "waitEvent",
			Tooltip:   "Wait Event",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		sqlExpr: "s.wait_event",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "application",
			Tooltip:   "Application",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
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
		sqlExpr: "s.client_addr::pg_catalog.text",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "queryStart",
			Tooltip:   "Query Start",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummaryMax,
		},
		sqlExpr: "pg_catalog.to_char(s.query_start, 'YYYY-MM-DD\"T\"HH24:MI:SS.FF3')",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "elapsedMs",
			Tooltip:       "Elapsed",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Transform:     funcapi.FieldTransformDuration,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMax,
		},
		sqlExpr:     "CASE WHEN s.query_start IS NULL THEN 0 ELSE EXTRACT(EPOCH FROM (pg_catalog.clock_timestamp() OPERATOR(pg_catalog.-) s.query_start)) OPERATOR(pg_catalog.*) 1000 END",
		sortOpt:     true,
		defaultSort: true,
		sortLbl:     "Running queries by Elapsed Time",
	},
}
