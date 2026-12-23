// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

const (
	runningQueriesMethodID = "running-queries"
	runningQueriesHelp     = "SQL queries that run now, nested under the session that blocks them. Also lists idle sessions that block others or hold an open transaction. WARNING: Query text may contain unmasked literals (potential PII)."

	// runningQueriesLimit is the highest number of rows. Sessions that block a listed one count too.
	runningQueriesLimit = 500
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
	textColumn(
		"Blocked By",
		"Every session that this one waits for. It is nested under the first. When SQL Server cannot name the "+
			"session, this tells why.",
		runningQueryBlockedBy,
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
	runningQueriesColumn{
		ColumnMeta: queryColumnMeta(
			"Query",
			"The statement that runs now. For an idle session, the last text it ran, which may not be the "+
				"statement that took the lock. The command for a request without text. Empty if a blocker resumed between reads.",
		),
		value: func(r *sessionRow) any { return optional(runningQueryText(r)) },
	},
	textColumn(
		"Database",
		"The database that the session uses",
		func(r *sessionRow) string { return r.database },
	),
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
	textColumn(
		"Login",
		"SQL Server login that the session runs as",
		func(r *sessionRow) string { return r.session.login },
	),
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
	countColumn(
		"Open Transactions",
		"Transactions that are open. Their locks stay until they end.",
		func(r *sessionRow) any { return r.openTransactions },
	),
), []runningQueriesColumn{
	{
		ColumnMeta: keyColumnMeta("Row ID", "Session and request ID, or only the session ID when no request was sampled"),
		value:      func(r *sessionRow) any { return runningQueryRowID(r) },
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

func textColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}
}

func countColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Sortable:  true,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}
}

// durationColumnMeta describes a column with milliseconds.
func durationColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:          name,
		Tooltip:       tooltip,
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		Transform:     funcapi.FieldTransformDuration,
		DecimalPoints: 2,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}
}

func timeColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeTimestamp,
		Transform: funcapi.FieldTransformDatetime,
		Sort:      funcapi.FieldSortDescending,
		Sortable:  true,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}
}

func queryColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformSQL,
		Sort:      funcapi.FieldSortAscending,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		FullWidth: true,
		Wrap:      true,
	}
}

// keyColumnMeta describes the column that identifies a row.
func keyColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		UniqueKey: true,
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

func optional(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func optionalTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

// runningQueryRowID identifies a row within one response.
func runningQueryRowID(r *sessionRow) string {
	if r.sessionOnly {
		return strconv.Itoa(r.sessionID)
	}
	return fmt.Sprintf("%d:%d", r.sessionID, r.requestID)
}

func runningQueryText(r *sessionRow) string {
	switch {
	case r.text.encrypted:
		return "-- Text not available: the module is encrypted"
	case r.text.locked:
		return "-- Text not available: the module is being changed"
	default:
		return cmp.Or(r.text.sql, r.command)
	}
}

func runningQueryBlockedBy(r *sessionRow) string {
	names := make([]string, len(r.blockers))
	for i, blocker := range r.blockers {
		names[i] = blockerName(blocker.sessionID)
	}
	return strings.Join(names, ", ")
}

// blockerName explains the IDs that stand for a blocker without a name.
func blockerName(sessionID int) string {
	switch sessionID {
	case -2:
		return "orphaned distributed transaction (-2)"
	case -3:
		return "deferred recovery transaction (-3)"
	case -4:
		return "latch owner in transition (-4)"
	case unknownBlocker:
		return "unknown session"
	default:
		return strconv.Itoa(sessionID)
	}
}

func isolationLevelName(level int) string {
	switch level {
	case 1:
		return "Read Uncommitted"
	case 2:
		return "Read Committed"
	case 3:
		return "Repeatable Read"
	case 4:
		return "Serializable"
	case 5:
		return "Snapshot"
	default:
		return "" // unspecified
	}
}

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

// funcRunningQueries lists what runs now and which session blocks which.
type funcRunningQueries struct {
	router *router
}

func newFuncRunningQueries(r *router) *funcRunningQueries {
	return &funcRunningQueries{
		router: r,
	}
}

var _ funcapi.MethodHandler = (*funcRunningQueries)(nil)

func (f *funcRunningQueries) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	if f.router.cfg.RunningQueries.Disabled {
		return nil, errors.New("running-queries function disabled in configuration")
	}
	return []funcapi.ParamConfig{funcapi.BuildSortParam(runningQueriesColumns)}, nil
}

func (f *funcRunningQueries) Cleanup(context.Context) {}

func (f *funcRunningQueries) Handle(
	ctx context.Context,
	_ string,
	params funcapi.ResolvedParams,
) *funcapi.FunctionResponse {
	r := f.router
	if r.cfg.RunningQueries.Disabled {
		return funcapi.UnavailableResponse("running-queries function has been disabled in configuration")
	}
	sortCol := runningQueriesSortColumn(params.GetOne(paramSort))
	timeout := r.cfg.runningQueriesTimeout()
	queryCtx, cancel := context.WithTimeout(ctx, timeout.value)
	defer cancel()

	var rows []*sessionRow
	var failure *funcapi.FunctionResponse
	err := r.deps.WithSession(queryCtx, func(db Queryer, server ServerInfo) {
		var readErr error
		rows, readErr = f.readRows(queryCtx, sessionReader{
			db:     db,
			server: server,
		}, sortCol)
		if readErr != nil {
			failure = f.errorResponse(queryCtx, timeout, server, readErr)
		}
	})
	if err != nil {
		return timeout.serverInfoError(queryCtx, err)
	}
	if failure != nil {
		return failure
	}
	return runningQueriesResponse(rows, sortCol)
}

func (f *funcRunningQueries) readRows(
	ctx context.Context,
	reader sessionReader,
	sortCol runningQueriesColumn,
) ([]*sessionRow, error) {
	rows, err := reader.readSessions(ctx)
	if err != nil {
		return nil, err
	}
	tree, err := linkBlockingTree(ctx, rows)
	if err != nil {
		return nil, err
	}
	sortRunningQueries(rows, sortCol)
	rows, err = tree.limitRows(ctx, rows, runningQueriesLimit)
	if err != nil {
		return nil, err
	}
	if err := reader.readDetails(ctx, rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func (f *funcRunningQueries) errorResponse(
	ctx context.Context,
	timeout mssqlFunctionTimeout,
	server ServerInfo,
	err error,
) *funcapi.FunctionResponse {
	if response := timeout.contextError(ctx, err); response != nil {
		return response
	}
	if isPermissionError(err) {
		permission := server.serverStatePermission()
		return funcapi.ErrorResponse(
			403,
			"running-queries requires %s permission. Grant with: GRANT %s TO [netdata_user];",
			permission,
			permission,
		)
	}
	return funcapi.ErrorResponse(500, "running queries query failed: %v", err)
}

// runningQueriesSortColumn returns the column of a sort option, or the default one.
func runningQueriesSortColumn(option string) runningQueriesColumn {
	var defaultCol runningQueriesColumn
	for _, col := range runningQueriesColumns {
		if col.sort == nil {
			continue
		}
		if col.sort.id == option {
			return col
		}
		if col.sort.isDefault {
			defaultCol = col
		}
	}
	return defaultCol
}

// sortRunningQueries orders rows by the column, highest first, then by the longest duration.
func sortRunningQueries(rows []*sessionRow, col runningQueriesColumn) {
	descending := func(a, b *sessionRow, value func(*sessionRow) (int64, bool)) int {
		aValue, aOK := value(a)
		bValue, bOK := value(b)
		switch {
		case aOK && bOK:
			return cmp.Compare(bValue, aValue)
		case aOK:
			return -1
		case bOK:
			return 1
		default:
			return 0
		}
	}
	slices.SortStableFunc(rows, func(a, b *sessionRow) int {
		return cmp.Or(
			descending(a, b, col.sort.value),
			descending(a, b, func(r *sessionRow) (int64, bool) { return int64(r.duration), r.hasDuration }),
			compareSessionRows(a, b),
		)
	})
}

func runningQueriesResponse(rows []*sessionRow, sortCol runningQueriesColumn) *funcapi.FunctionResponse {
	cols := slices.Clone(runningQueriesColumns)
	if !sortCol.sort.isDefault {
		// A tree keeps children under their parent, which would hide the order that was asked for.
		for i := range cols {
			cols[i].TreeParent = ""
		}
	}
	data := make([][]any, len(rows))
	for i, row := range rows {
		data[i] = make([]any, len(cols))
		for j, col := range cols {
			data[i][j] = col.value(row)
		}
	}
	return &funcapi.FunctionResponse{
		Status: 200,
		Help:   runningQueriesHelp,
		Columns: funcapi.Columns(cols, func(c runningQueriesColumn) funcapi.ColumnMeta {
			return c.ColumnMeta
		}).BuildColumns(),
		Data:              data,
		DefaultSortColumn: sortCol.Name,
		RequiredParams:    []funcapi.ParamConfig{funcapi.BuildSortParam(cols)},
	}
}
