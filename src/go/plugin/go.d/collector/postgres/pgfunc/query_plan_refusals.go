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

// Refusals found while reading the statement text and its database from the statistics view.
const (
	reasonHiddenText    = "the monitoring user cannot see its text (grant it pg_read_all_stats)"
	reasonTruncated     = "pg_stat_monitor shortened its text (pg_stat_monitor.pgsm_query_max_len)"
	reasonSQLASCII      = "SQL_ASCII has no declared character encoding for the statement"
	reasonNoDatabase    = "its database no longer exists"
	reasonCannotConnect = "the monitoring login cannot connect to its database"
	// reasonEncodingFormat takes the encoding pg_stat_monitor recorded the text in.
	reasonEncodingPrefix = "pg_stat_monitor recorded its text in "
	reasonEncodingFormat = reasonEncodingPrefix + "%s, which differs from the listing database encoding"
	reasonGone           = "it is no longer in the statistics view"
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
	reasonPartialPlan  = "PostgreSQL omitted partition scans during initialization, so the complete generic plan is unavailable"
)

// Role refusals: planRoleDecision.reason maps the role check's decisions to them.
const (
	reasonRoleCannotAssume = "its role cannot assume the monitoring role, and planning it as the monitoring role could " +
		"run that role's functions with the monitoring role's privileges. To plan such statements, set " +
		"functions.query_plan.plan_all_statements; see the setup documentation for the risk"
	reasonUnsafeWidening  = "plan_all_statements needs a non-superuser monitoring role without server-file access; see the setup documentation"
	reasonSwitchedMonitor = "default planning requires the monitoring login, session role and effective role to match"
	reasonMissingPlanRole = "the recorded statement role no longer exists or its identity is unavailable"
	reasonUnknownMonitor  = "could not establish the login, session and effective roles of the monitoring connection"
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
		return reasonPartialPlan
	default:
		return ""
	}
}
