// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

// Column keys, which the dashboard shows as headers.
const (
	runningColSession         = "Session"
	runningColBlockedSessions = "Blocked Sessions"
	runningColParent          = "Parent"
)

type runningQueriesColumn struct {
	funcapi.ColumnMeta
	value func(*sessionRow) any // nil when the value is not known or does not apply
	sort  *runningQueriesSort   // nil for a column that the server does not sort by
}

type runningQueriesSort struct {
	id        string // option ID; a Function call cannot carry a column key with a space
	label     string
	isDefault bool
	// value returns the sort key, highest first, and false for a row without one, which goes last.
	value func(*sessionRow) (int64, bool)
}

// funcapi.SortableColumn implementation, called only for columns with a sort.
func (c runningQueriesColumn) IsSortOption() bool  { return c.sort != nil }
func (c runningQueriesColumn) SortLabel() string   { return c.sort.label }
func (c runningQueriesColumn) IsDefaultSort() bool { return c.sort.isDefault }
func (c runningQueriesColumn) ColumnName() string  { return c.sort.id }
func (c runningQueriesColumn) SortColumn() string  { return c.Name }

// runningQueriesColumns are in display order: visible columns first.
var runningQueriesColumns = slices.Concat(shown(
	runningQueriesColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:       runningColSession,
			Tooltip:    "Session ID. A session is nested under the one that blocks it.",
			Type:       funcapi.FieldTypeInteger,
			Transform:  funcapi.FieldTransformNone,
			Sort:       funcapi.FieldSortAscending,
			Sortable:   true,
			Sticky:     true,
			Summary:    funcapi.FieldSummaryCount,
			Filter:     funcapi.FieldFilterRange,
			TreeParent: runningColParent,
		},
		value: func(r *sessionRow) any { return r.sessionID },
	},
	countColumn(
		runningColBlockedSessions,
		"Sessions that wait for this one, directly or through another session. A session that waits for several "+
			"others counts only for the first, which it is nested under.",
		func(r *sessionRow) any { return r.blockedSessions },
	).sortedBy(runningQueriesSort{
		id:        "blockedSessions",
		label:     "Sessions that block the most others",
		isDefault: true,
		value:     func(r *sessionRow) (int64, bool) { return int64(r.blockedSessions), true },
	}),
	runningQueriesColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "Status",
			Tooltip:       "Status of the request, or sleeping for a session that runs none",
			Type:          funcapi.FieldTypeString,
			Visualization: funcapi.FieldVisualPill,
			Transform:     funcapi.FieldTransformNone,
			Sort:          funcapi.FieldSortAscending,
			Sortable:      true,
			Summary:       funcapi.FieldSummaryCount,
			Filter:        funcapi.FieldFilterMultiselect,
		},
		value: func(r *sessionRow) any { return optional(r.status) },
	},
	textColumn(
		"Application",
		"Application name from the connection string",
		func(r *sessionRow) string { return r.session.application },
	),
	textColumn(
		"Host",
		"Name of the client computer, as the client reports it",
		func(r *sessionRow) string { return r.session.host },
	),
	durationColumn(
		"Duration",
		"Time since the request started. For an idle session, time since its last request ended.",
		func(r *sessionRow) (time.Duration, bool) { return r.duration, r.hasDuration },
	).sortedBy(runningQueriesSort{
		id:    "duration",
		label: "Longest duration",
		value: func(r *sessionRow) (int64, bool) { return int64(r.duration), r.hasDuration },
	}),
	runningQueriesColumn{
		ColumnMeta: queryColumnMeta(
			"Query",
			"The statement that runs now. For an idle session, the last text it ran, which may not be the "+
				"statement that took the lock. The command for a request without text. Empty if a blocker resumed between reads.",
		),
		value: func(r *sessionRow) any { return optional(r.queryText()) },
	},
	runningQueriesColumn{
		ColumnMeta: noteColumnMeta(
			"Whether the session is idle, so that Query is only its last one, and for how long its transaction is open",
		),
		value: func(r *sessionRow) any { return optional(r.note()) },
	},
	textColumn(
		"Login",
		"SQL Server login that the session runs as",
		func(r *sessionRow) string { return r.session.login },
	),
	countColumn(
		"Open Transactions",
		"Transactions that are open. Their locks stay until they end.",
		func(r *sessionRow) any { return r.openTransactions },
	),
	textColumn(
		"Blocked By",
		"Every session that this one waits for. It is nested under the first. For memory, the sessions that hold the "+
			"most. When SQL Server cannot name the session, this tells why.",
		(*sessionRow).blockedBy,
	),
	textColumn(
		"Wait Type",
		"What the request waits for now. Empty when it does not wait.",
		func(r *sessionRow) string { return r.wait.waitType },
	),
	durationColumn(
		"Wait Time",
		"How long the request has been in this wait",
		func(r *sessionRow) (time.Duration, bool) { return r.wait.time, r.wait.waitType != "" },
	).sortedBy(runningQueriesSort{
		id:    "waitTime",
		label: "Longest wait",
		value: func(r *sessionRow) (int64, bool) { return int64(r.wait.time), r.wait.waitType != "" },
	}),
	wrapped(textColumn(
		"Wait Resource",
		"The lock, page or other resource that the request waits for",
		func(r *sessionRow) string { return r.wait.resource },
	)),
	textColumn(
		"Database",
		"The database that the session uses",
		func(r *sessionRow) string { return r.database },
	),
), []runningQueriesColumn{
	{
		ColumnMeta: keyColumnMeta(
			"Row ID",
			"Session and request ID, or only the session ID when no request was sampled",
		),
		value: func(r *sessionRow) any { return runningQueryRowID(r) },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      runningColParent,
			Tooltip:   "Row ID of the session that this one is nested under",
			Type:      funcapi.FieldTypeString,
			Transform: funcapi.FieldTransformNone,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			Filter:    funcapi.FieldFilterNone,
		},
		value: func(r *sessionRow) any {
			if r.parent == nil {
				return nil
			}
			return runningQueryRowID(r.parent)
		},
	},
	textColumn(
		"Wait Category",
		"Group of the wait type, the same as in the wait charts",
		func(r *sessionRow) string {
			if r.wait.waitType == "" {
				return ""
			}
			return waitcategory.Of(r.wait.waitType)
		},
	),
	durationColumn(
		"CPU Time",
		"CPU time of the request so far",
		func(r *sessionRow) (time.Duration, bool) { return r.cpuTime, !r.sessionOnly },
	).sortedBy(runningQueriesSort{
		id:    "cpuTime",
		label: "Most CPU time",
		value: func(r *sessionRow) (int64, bool) { return int64(r.cpuTime), !r.sessionOnly },
	}),
	countColumn(
		"Logical Reads",
		"Pages read from memory by the request so far. SQL Server does not update this while a parallel query runs "+
			"in row mode.",
		ofRequest(func(r *sessionRow) any { return r.logicalReads }),
	).sortedBy(runningQueriesSort{
		id:    "logicalReads",
		label: "Most logical reads",
		value: func(r *sessionRow) (int64, bool) { return r.logicalReads, !r.sessionOnly },
	}),
	countColumn(
		"Writes",
		"Pages written by the request so far. SQL Server does not update this while a parallel query runs in row mode.",
		ofRequest(func(r *sessionRow) any { return r.writes }),
	),
	textColumn(
		"Command",
		"Kind of command that runs, such as SELECT or BACKUP DATABASE",
		func(r *sessionRow) string { return r.command },
	),
	textColumn(
		"Isolation Level",
		"Transaction isolation level of the request or session",
		func(r *sessionRow) string { return isolationLevelName(r.isolationLevel) },
	),
	timeColumn(
		"Transaction Start",
		"When the oldest open transaction of the session began",
		func(r *sessionRow) time.Time { return r.transactionStart },
	),
	timeColumn(
		"Request Start",
		"When the request started. For a blocker that resumed between reads, the session’s last request start.",
		func(r *sessionRow) time.Time { return r.requestStart },
	),
	timeColumn(
		"Login Time",
		"When the session logged in",
		func(r *sessionRow) time.Time { return r.session.loginTime },
	),
	textColumn(
		"Client Address",
		"Network address that the session connects from",
		func(r *sessionRow) string { return r.clientAddress },
	),
	textColumn(
		"Query Hash",
		"Hash that queries with the same logic share. Top Queries and Query History show it too.",
		func(r *sessionRow) string { return r.queryHash },
	),
})

func textColumn(name, tooltip string, value func(*sessionRow) string) runningQueriesColumn {
	return runningQueriesColumn{
		ColumnMeta: textColumnMeta(name, tooltip),
		value:      func(r *sessionRow) any { return optional(value(r)) },
	}
}

func countColumn(name, tooltip string, value func(*sessionRow) any) runningQueriesColumn {
	return runningQueriesColumn{
		ColumnMeta: countColumnMeta(name, tooltip),
		value:      value,
	}
}

func durationColumn(name, tooltip string, value func(*sessionRow) (time.Duration, bool)) runningQueriesColumn {
	return runningQueriesColumn{
		ColumnMeta: durationColumnMeta(name, tooltip),
		value: func(r *sessionRow) any {
			if d, ok := value(r); ok {
				return d.Milliseconds()
			}
			return nil
		},
	}
}

func timeColumn(name, tooltip string, value func(*sessionRow) time.Time) runningQueriesColumn {
	return runningQueriesColumn{
		ColumnMeta: timeColumnMeta(name, tooltip),
		value:      func(r *sessionRow) any { return optionalTime(value(r)) },
	}
}

func shown(cols ...runningQueriesColumn) []runningQueriesColumn {
	for i := range cols {
		cols[i].Visible = true
	}
	return cols
}

func wrapped(col runningQueriesColumn) runningQueriesColumn {
	col.Wrap = true
	return col
}

func (c runningQueriesColumn) sortedBy(sort runningQueriesSort) runningQueriesColumn {
	c.sort = &sort
	return c
}

// ofRequest leaves out a value when no request was sampled.
func ofRequest(value func(*sessionRow) any) func(*sessionRow) any {
	return func(r *sessionRow) any {
		if r.sessionOnly {
			return nil
		}
		return value(r)
	}
}

// runningQueryRowID identifies a row within one response.
func runningQueryRowID(r *sessionRow) string {
	if r.sessionOnly {
		return strconv.Itoa(r.sessionID)
	}
	return fmt.Sprintf("%d:%d", r.sessionID, r.requestID)
}
