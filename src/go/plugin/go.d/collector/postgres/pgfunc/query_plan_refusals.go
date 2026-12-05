// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/sqlcheck"
)

// notExplainedResponse refuses to explain the statement for the reason given.
func notExplainedResponse(reason string) *funcapi.FunctionResponse {
	return funcapi.ErrorResponse(400, "Netdata does not explain this statement: %s", reason)
}

// Provider refusals shown for statements whose complete text cannot be used.
const (
	reasonHiddenText = "the monitoring user cannot see its text (grant it pg_read_all_stats)"
	reasonTruncated  = "pg_stat_monitor shortened its text (pg_stat_monitor.pgsm_query_max_len)"
	reasonSQLASCII   = "SQL_ASCII has no declared character encoding for the statement"
	reasonNoDatabase = "its database no longer exists"
)

// Reasons a statement is not explained. They are shown to the operator.
const (
	reasonUnreadable   = "Netdata could not read the statement text (an unterminated quote or comment, or junk after a number)"
	reasonStructure    = "Netdata could not identify the query commands"
	reasonMultiple     = "the text holds more than one statement"
	reasonModifiesData = "it modifies data"
	reasonLocksRows    = "it locks rows (FOR UPDATE or FOR SHARE)"
	reasonCreatesTable = "it creates a table (SELECT INTO)"
	reasonNotRead      = "only SELECT, VALUES, TABLE and WITH statements are explained"
)

// statementRefusalReason returns the operator text for a statement refusal, or "" when the statement may be explained.
func statementRefusalReason(refusal sqlcheck.Refusal) string {
	switch refusal {
	case sqlcheck.RefusalUnreadable:
		return reasonUnreadable
	case sqlcheck.RefusalStructure:
		return reasonStructure
	case sqlcheck.RefusalMultiple:
		return reasonMultiple
	case sqlcheck.RefusalModifiesData:
		return reasonModifiesData
	case sqlcheck.RefusalLocksRows:
		return reasonLocksRows
	case sqlcheck.RefusalCreatesTable:
		return reasonCreatesTable
	case sqlcheck.RefusalNotRead:
		return reasonNotRead
	default:
		return ""
	}
}

// planRefusal returns why a decoded generic plan is not shown, or "" when it may be shown.
func planRefusal(in explain.Inspection, version int) string {
	switch {
	case in.ModifiesData:
		return reasonModifiesData
	case in.LocksRows:
		return reasonLocksRows
	case version < pgVersion16 && in.RemovedSubplans:
		return "PostgreSQL omitted partition scans during initialization, so the complete generic plan is unavailable"
	default:
		return ""
	}
}
