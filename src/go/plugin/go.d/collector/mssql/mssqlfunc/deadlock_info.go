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

	mssqlDriver "github.com/microsoft/go-mssqldb"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc/internal/deadlock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	deadlockInfoMethodID = "deadlock-info"
	deadlockInfoHelp     = "Deadlocks recorded by SQL Server Extended Events in the selected timeframe. " +
		"Not recorded and May be incomplete rows flag gaps and uncertain coverage, including earlier event session runs. " +
		"The deadlocks chart counts victims, and one deadlock can have several. " +
		"WARNING: Query text and lock names may contain unmasked literals (potential PII)."

	deadlockInfoAzureSQLDatabaseUnavailable = "deadlock-info is unavailable on Azure SQL Database because it has no " +
		"built-in system_health Extended Events session"

	paramDeadlockView       = "view"
	deadlockViewList        = "deadlocks"
	deadlockViewPatterns    = "patterns"
	deadlockPatternLimit    = 500
	deadlockNoticeSeverity  = "warning"
	deadlockDefaultSeverity = "normal"
)

var deadlockViewParam = funcapi.ParamConfig{
	ID:        paramDeadlockView,
	Name:      "Show",
	Help:      "List each deadlock, or count deadlocks of the same queries on the same objects",
	Selection: funcapi.ParamSelect,
	Options: []funcapi.ParamOption{
		{
			ID:      deadlockViewList,
			Name:    "Each deadlock",
			Default: true,
		},
		{
			ID:   deadlockViewPatterns,
			Name: "Repeated deadlocks",
		},
	},
	UniqueView: true,
}

func deadlockInfoFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             deadlockInfoMethodID,
		Name:           "Deadlock Info",
		UpdateEvery:    10,
		Help:           deadlockInfoHelp,
		RequireCloud:   true,
		RawRequest:     true,
		ManagedInfo:    true,
		HasHistory:     true,
		AcceptedParams: []string{funcapi.ParamAfter, funcapi.ParamBefore},
		RequiredParams: []funcapi.ParamConfig{deadlockViewParam},
	}
}

// funcDeadlockInfo shows the deadlocks that SQL Server recorded.
type funcDeadlockInfo struct {
	router *router
}

func newFuncDeadlockInfo(r *router) *funcDeadlockInfo {
	return &funcDeadlockInfo{
		router: r,
	}
}

var _ funcapi.RawMethodHandler = (*funcDeadlockInfo)(nil)

// MethodParams and Handle serve structured requests only; HandleRaw answers for this method.
func (f *funcDeadlockInfo) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	return nil, fmt.Errorf("method %s takes raw requests", method)
}

func (f *funcDeadlockInfo) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

func (f *funcDeadlockInfo) Cleanup(context.Context) {}

func (f *funcDeadlockInfo) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	r := f.router
	if r.cfg.DeadlockInfo.Disabled {
		return funcapi.UnavailableResponse("deadlock-info function has been disabled in configuration")
	}
	if req.Info {
		return &funcapi.FunctionResponse{
			Status:         200,
			RequiredParams: []funcapi.ParamConfig{deadlockViewParam},
		}
	}
	query, err := parseDeadlockQuery(req, time.Now())
	if err != nil {
		return funcapi.ErrorResponse(400, "%s", err)
	}

	timeout := r.cfg.deadlockInfoTimeout()
	queryCtx, cancel := context.WithTimeout(ctx, timeout.value)
	defer cancel()

	var history *deadlockHistory
	var failure *funcapi.FunctionResponse
	err = r.deps.WithFunctionConnection(queryCtx, func(db Queryer, server ServerInfo) {
		if server.AzureSQLDatabase {
			failure = funcapi.UnavailableResponse(deadlockInfoAzureSQLDatabaseUnavailable)
			return
		}
		reader := &deadlockReader{
			db:            db,
			server:        server,
			log:           r.log,
			extraSession:  r.cfg.deadlockInfoSessionName(),
			useRingBuffer: r.cfg.DeadlockInfo.UseRingBuffer,
			after:         query.after,
			before:        query.before,
		}
		var readErr error
		history, readErr = reader.read(queryCtx, query.view)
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
	return deadlockResponse(history)
}

func deadlockResponse(history *deadlockHistory) *funcapi.FunctionResponse {
	var columns map[string]any
	var data [][]any
	if history.patterns != nil {
		columns, data = buildTable(deadlockPatternColumns, history.patternRows(), func(row *deadlockPatternRow) string {
			return cmp.Or(row.severity, deadlockDefaultSeverity)
		})
	} else {
		columns, data = buildTable(deadlockColumns, history.deadlockRows(), func(row *deadlockRow) string {
			return cmp.Or(row.severity, deadlockDefaultSeverity)
		})
	}
	response := &funcapi.FunctionResponse{
		Status:  200,
		Help:    deadlockInfoHelp,
		Columns: columns,
		// Without a default sort column the dashboard keeps this order and draws the tree.
		Data:           data,
		RequiredParams: []funcapi.ParamConfig{deadlockViewParam},
	}
	if len(data) == 0 {
		response.Message = "SQL Server has no record of a deadlock."
	}
	return response
}

func (f *funcDeadlockInfo) errorResponse(
	ctx context.Context,
	timeout mssqlFunctionTimeout,
	server ServerInfo,
	err error,
) *funcapi.FunctionResponse {
	if response := timeout.contextError(ctx, err); response != nil {
		return response
	}
	if _, ok := errors.AsType[deadlockUnavailable](err); ok {
		return funcapi.UnavailableResponse(err.Error())
	}
	if isPermissionError(err) {
		return funcapi.ErrorResponse(403, "%s", server.deadlockPermissionMessage())
	}
	f.router.log.Warningf("deadlock-info: query failed: %v", err)
	return funcapi.ErrorResponse(500, "deadlock query failed: %v", err)
}

type deadlockQuery struct {
	view          string
	after, before time.Time // zero: no limit
}

func parseDeadlockQuery(req funcapi.RawMethodRequest, now time.Time) (deadlockQuery, error) {
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return deadlockQuery{}, err
	}
	view, err := params.String(paramDeadlockView)
	if err != nil {
		return deadlockQuery{}, err
	}
	switch view {
	case "":
		view = deadlockViewList
	case deadlockViewList, deadlockViewPatterns:
	default:
		return deadlockQuery{}, fmt.Errorf("unknown view %q", view)
	}
	after, before, err := requestedTimeRange(params, now, 0)
	if err != nil {
		return deadlockQuery{}, err
	}
	query := deadlockQuery{
		view: view,
	}
	if params.Has(funcapi.ParamAfter) {
		query.after = after
	}
	// A timeframe that ends now includes what SQL Server records during the request.
	if now.Sub(before) >= time.Second {
		query.before = before
	}
	return query, nil
}

// deadlockRow is a deadlock, one of its sessions, or a notice.
type deadlockRow struct {
	id, parent string
	name       string
	at         time.Time
	severity   string
	notice     string

	deadlock *recordedDeadlock // nil for a notice
	repeats  int
	session  *deadlock.Session // nil for the deadlock itself and for a notice
}

type historyNotice struct {
	name string
	at   time.Time
	text string
	info bool // nothing is wrong
}

// notices are what the reader of the list must know. They come first.
func (h *deadlockHistory) notices() []historyNotice {
	var notices []historyNotice
	for _, gap := range h.gaps {
		notice := historyNotice{
			name: "Not recorded",
			at:   gap.from,
			text: gap.text,
		}
		if gap.uncertain {
			notice.name = "May be incomplete"
		}
		if !gap.from.IsZero() {
			notice.text = fmt.Sprintf("For %s from this time: %s", formatGapDuration(gap.to.Sub(gap.from)), gap.text)
		}
		notices = append(notices, notice)
	}
	for _, problem := range h.problems {
		notices = append(notices, historyNotice{
			name: "May be incomplete",
			text: problem,
		})
	}
	if h.unreadable > 0 {
		notices = append(notices, historyNotice{
			name: "May be incomplete",
			text: fmt.Sprintf("Netdata could not read %s.", counted(h.unreadable, "deadlock record")),
		})
	}
	if h.total == 0 && !h.latest.IsZero() && h.unreadable == 0 {
		latest := historyNotice{
			name: "Latest report",
			at:   h.latest,
			text: "This is the latest deadlock report available from the sources Netdata could read.",
			info: true,
		}
		if len(notices) == 0 {
			latest.name = "No deadlocks"
			latest.text = "The selected timeframe has no deadlocks. This is the time of the latest one on record."
		}
		notices = append(notices, latest)
	}
	return notices
}

func (n *historyNotice) severity() string {
	if n.info {
		return deadlockDefaultSeverity
	}
	return deadlockNoticeSeverity
}

// formatGapDuration rounds a duration to its two largest units.
func formatGapDuration(d time.Duration) string {
	const day = 24 * time.Hour
	switch {
	case d >= day:
		d = d.Round(time.Hour)
		return fmt.Sprintf("%dd %dh", d/day, d%day/time.Hour)
	case d >= time.Hour:
		d = d.Round(time.Minute)
		return fmt.Sprintf("%dh %dm", d/time.Hour, d%time.Hour/time.Minute)
	default:
		if d < time.Second {
			return "less than 1s"
		}
		return d.Round(time.Second).String()
	}
}

func counted(n int, name string) string {
	if n == 1 {
		return "1 " + name
	}
	return strconv.Itoa(n) + " " + name + "s"
}

func (h *deadlockHistory) deadlockRows() []*deadlockRow {
	var rows []*deadlockRow
	addNotice := func(notice historyNotice) {
		rows = append(rows, &deadlockRow{
			id:       fmt.Sprintf("notice %d", len(rows)+1),
			name:     notice.name,
			at:       notice.at,
			severity: notice.severity(),
			notice:   notice.text,
		})
	}
	for _, notice := range h.notices() {
		addNotice(notice)
	}
	if omitted := h.total - len(h.deadlocks); omitted > 0 {
		addNotice(historyNotice{
			name: "More deadlocks",
			at:   h.deadlocks[len(h.deadlocks)-1].at,
			text: fmt.Sprintf(
				"%s at or before this time were omitted. Select a shorter timeframe, or show repeated deadlocks to "+
					"count identified patterns.",
				counted(omitted, "deadlock"),
			),
		})
	}
	for i := range h.deadlocks {
		d := &h.deadlocks[i]
		repeats := h.repeats[d.patternID]
		rows = append(rows, &deadlockRow{
			id:       d.id,
			name:     counted(len(d.Sessions), "session") + ", " + counted(d.Victims(), "victim"),
			at:       d.at,
			deadlock: d,
			repeats:  repeats,
		})
		for j := range d.Sessions {
			rows = append(rows, &deadlockRow{
				id:       fmt.Sprintf("%s session %d", d.id, j+1),
				parent:   d.id,
				name:     "Session " + strconv.Itoa(d.Sessions[j].ID),
				at:       d.at,
				deadlock: d,
				repeats:  repeats,
				session:  &d.Sessions[j],
			})
		}
	}
	return rows
}

// deadlockPatternRow is a kind of deadlock, or a notice.
type deadlockPatternRow struct {
	id       string
	at       time.Time
	severity string
	notice   string
	pattern  *deadlockPattern // nil for a notice
}

// patternRows returns what happened most often first.
func (h *deadlockHistory) patternRows() []*deadlockPatternRow {
	var rows []*deadlockPatternRow
	addNotice := func(notice historyNotice) {
		rows = append(rows, &deadlockPatternRow{
			id:       fmt.Sprintf("notice %d", len(rows)+1),
			at:       notice.at,
			severity: notice.severity(),
			notice:   notice.name + ". " + notice.text,
		})
	}
	for _, notice := range h.notices() {
		addNotice(notice)
	}
	if h.unidentified > 0 {
		addNotice(historyNotice{
			name: "Unidentified statements",
			text: fmt.Sprintf("Excluded %s from the ranking because at least one waiting statement was unknown. "+
				"Select Each deadlock to inspect the available details.", counted(h.unidentified, "deadlock")),
			info: true,
		})
	}
	patterns := make([]*deadlockPattern, 0, len(h.patterns))
	for _, pattern := range h.patterns {
		patterns = append(patterns, pattern)
	}
	slices.SortFunc(patterns, func(a, b *deadlockPattern) int {
		return cmp.Or(
			cmp.Compare(b.deadlocks, a.deadlocks),
			b.last.Compare(a.last),
			strings.Compare(a.ID, b.ID),
		)
	})
	if omitted := len(patterns) - deadlockPatternLimit; omitted > 0 {
		patterns = patterns[:deadlockPatternLimit]
		addNotice(historyNotice{
			name: "More deadlocks",
			text: fmt.Sprintf("%s omitted after ranking by count and most recent deadlock.", counted(omitted, "row")),
		})
	}
	for _, pattern := range patterns {
		rows = append(rows, &deadlockPatternRow{
			id:      pattern.ID,
			pattern: pattern,
		})
	}
	return rows
}

func statementName(s deadlock.Statement) string {
	if s.Procedure == "" {
		return ""
	}
	return s.Procedure + ", line " + strconv.Itoa(s.Line)
}

func lockNames(locks []deadlock.Lock) string {
	names := make([]string, len(locks))
	for i, lock := range locks {
		names[i] = lock.String()
	}
	return strings.Join(names, "; ")
}

func (p *deadlockPattern) text() string {
	lines := make([]string, len(p.Sides))
	for i, side := range p.Sides {
		statement := strmutil.TruncateText(side.Statement.Text, maxQueryTextLength/8)
		if name := statementName(side.Statement); name != "" {
			statement = strings.TrimSuffix(name+": "+statement, ": ")
		}
		lines[i] = statement
		if len(side.Waited) > 0 {
			lines[i] += " waited for " + lockNames(side.Waited)
		}
		if len(p.Sides) > 1 {
			lines[i] = strconv.Itoa(i+1) + ". " + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

func (p *deadlockPattern) objects() string {
	var names nameList
	for _, side := range p.Sides {
		for _, lock := range side.Waited {
			names.add(lock.Object)
		}
	}
	return names.String()
}

// valueColumn is a column with the way to get its value from a row. The value is nil when it does not apply.
type valueColumn[T any] struct {
	funcapi.ColumnMeta
	value func(T) any
}

// buildTable returns the columns and the data of a response. Rows have a severity, which gives them a color.
func buildTable[T any](columns []valueColumn[T], rows []T, severity func(T) string) (map[string]any, [][]any) {
	set := funcapi.Columns(columns, func(c valueColumn[T]) funcapi.ColumnMeta { return c.ColumnMeta })
	built := set.BuildColumns()
	built["rowOptions"] = funcapi.Column{
		Index:         len(columns),
		Name:          "rowOptions",
		Type:          funcapi.FieldTypeNone,
		Visualization: funcapi.FieldVisualRowOptions,
		Dummy:         true,
	}.BuildColumn()
	data := make([][]any, len(rows))
	for i, row := range rows {
		data[i] = make([]any, 0, len(columns)+1)
		for _, column := range columns {
			data[i] = append(data[i], column.value(row))
		}
		data[i] = append(data[i], map[string]any{"severity": severity(row)})
	}
	return built, data
}

const (
	deadlockColParent = "Parent"
	deadlockColRowID  = "Row ID"
)

// deadlockColumns are in display order: visible columns first.
var deadlockColumns = func() []valueColumn[*deadlockRow] {
	type column = valueColumn[*deadlockRow]
	session := func(value func(*deadlock.Session) any) func(*deadlockRow) any {
		return func(r *deadlockRow) any {
			if r.session == nil {
				return nil
			}
			return value(r.session)
		}
	}
	withPattern := func(value func(*deadlockRow) any) func(*deadlockRow) any {
		return func(r *deadlockRow) any {
			if r.deadlock == nil || r.deadlock.patternID == "" {
				return nil
			}
			return value(r)
		}
	}
	wrapped := func(meta funcapi.ColumnMeta) funcapi.ColumnMeta {
		meta.Wrap = true
		return meta
	}

	name := textColumnMeta("Deadlock", "A deadlock with its sessions, or a notice about the list")
	name.Sticky = true
	name.TreeParent = deadlockColParent
	role := textColumnMeta(
		"Role",
		"SQL Server ended the statement of a victim and rolled its transaction back. A survivor continued.",
	)
	role.Visualization = funcapi.FieldVisualPill

	visible := []column{
		{
			ColumnMeta: name,
			value:      func(r *deadlockRow) any { return r.name },
		},
		{
			ColumnMeta: timeColumnMeta("Time", "When SQL Server found the deadlock, by the clock of the server"),
			value:      func(r *deadlockRow) any { return optionalTime(r.at) },
		},
		{
			ColumnMeta: role,
			value: session(func(s *deadlock.Session) any {
				if s.Victim {
					return "Victim"
				}
				return "Survivor"
			}),
		},
		{
			ColumnMeta: textColumnMeta("Application", "Application name from the connection string"),
			value:      session(func(s *deadlock.Session) any { return optional(s.Application) }),
		},
		{
			ColumnMeta: textColumnMeta("Host", "Name of the client computer, as the client reports it"),
			value:      session(func(s *deadlock.Session) any { return optional(s.Host) }),
		},
		{
			ColumnMeta: textColumnMeta("Login", "SQL Server login of the session"),
			value:      session(func(s *deadlock.Session) any { return optional(s.Login) }),
		},
		{
			ColumnMeta: textColumnMeta("Database", "Recorded database name, Database ID N if only the ID is known, or empty"),
			value:      session(func(s *deadlock.Session) any { return optional(s.Database) }),
		},
		{
			ColumnMeta: textColumnMeta(
				"Procedure",
				"The stored procedure, function or trigger with the line of the statement. Empty for a query that the "+
					"client sent.",
			),
			value: session(func(s *deadlock.Session) any { return optional(statementName(s.Statement)) }),
		},
		{
			ColumnMeta: wrapped(queryColumnMeta(
				"Query",
				"The waiting statement. If the stack or batch cannot identify it, only the captured Batch is shown. "+
					"SQL Server does not identify which earlier statement took a lock.",
			)),
			value: func(r *deadlockRow) any {
				if r.session == nil {
					return optional(r.notice)
				}
				return optional(strmutil.TruncateText(r.session.Statement.Text, maxQueryTextLength))
			},
		},
		{
			ColumnMeta: wrapped(textColumnMeta("Held", "Locks that the session held and others waited for")),
			value:      session(func(s *deadlock.Session) any { return optional(lockNames(s.Held)) }),
		},
		{
			ColumnMeta: wrapped(textColumnMeta("Waited For", "Locks that the session waited for")),
			value:      session(func(s *deadlock.Session) any { return optional(lockNames(s.Waited)) }),
		},
		{
			ColumnMeta: textColumnMeta("Blocked By", "Sessions of the deadlock that held what this one waited for"),
			value: session(func(s *deadlock.Session) any {
				ids := make([]string, len(s.BlockedBy))
				for i, id := range s.BlockedBy {
					ids[i] = strconv.Itoa(id)
				}
				return optional(strings.Join(ids, ", "))
			}),
		},
		{
			ColumnMeta: durationColumnMeta("Wait Time", "How long the session had waited when SQL Server found the deadlock"),
			value:      session(func(s *deadlock.Session) any { return s.Wait.Milliseconds() }),
		},
		{
			ColumnMeta: countColumnMeta(
				"Same Pattern",
				"Deadlocks with the same queries and waits in this timeframe, including this one. "+
					"Empty if any waiting statement is unidentified.",
			),
			value: withPattern(func(r *deadlockRow) any { return r.repeats }),
		},
	}
	for i := range visible {
		visible[i].Visible = true
	}

	logUsed := countColumnMeta("Log Used", "Transaction log of the session in bytes. SQL Server prefers a victim with little.")
	logUsed.Units = "bytes"
	return append(
		visible,
		column{
			ColumnMeta: wrapped(queryColumnMeta("Batch", "The last batch that the client sent. SQL Server records only its beginning.")),
			value: session(func(s *deadlock.Session) any {
				return optional(strmutil.TruncateText(s.Batch, maxQueryTextLength))
			}),
		},
		column{
			ColumnMeta: textColumnMeta("Isolation Level", "Transaction isolation level of the session"),
			value:      session(func(s *deadlock.Session) any { return optional(s.IsolationLevel) }),
		},
		column{
			ColumnMeta: textColumnMeta("Transaction", "Name of the transaction"),
			value:      session(func(s *deadlock.Session) any { return optional(s.Transaction) }),
		},
		column{
			ColumnMeta: countColumnMeta("Open Transactions", "Transactions that the session had open"),
			value:      session(func(s *deadlock.Session) any { return s.OpenTransactions }),
		},
		column{
			ColumnMeta: logUsed,
			value:      session(func(s *deadlock.Session) any { return s.LogUsed }),
		},
		column{
			ColumnMeta: countColumnMeta(
				"Deadlock Priority",
				"DEADLOCK_PRIORITY of the session: SQL Server chooses the victim with the lowest value first",
			),
			value: session(func(s *deadlock.Session) any { return s.Priority }),
		},
		column{
			ColumnMeta: textColumnMeta("Pattern", "Identifies the queries and waits. Empty if any waiting statement is unidentified."),
			value:      withPattern(func(r *deadlockRow) any { return r.deadlock.patternID }),
		},
		column{
			ColumnMeta: textColumnMeta(deadlockColParent, "Row ID of the deadlock"),
			value:      func(r *deadlockRow) any { return optional(r.parent) },
		},
		column{
			ColumnMeta: keyColumnMeta(deadlockColRowID, "Time and number of the deadlock, and the session"),
			value:      func(r *deadlockRow) any { return r.id },
		},
	)
}()

// deadlockPatternColumns are in display order.
var deadlockPatternColumns = func() []valueColumn[*deadlockPatternRow] {
	type column = valueColumn[*deadlockPatternRow]
	pattern := func(value func(*deadlockPattern) any) func(*deadlockPatternRow) any {
		return func(r *deadlockPatternRow) any {
			if r.pattern == nil {
				return nil
			}
			return value(r.pattern)
		}
	}
	queries := textColumnMeta("Queries", "The waiting statements and what each waited for. A question mark replaces each literal. "+
		"Double-quoted text stays because it can be a name.")
	queries.Wrap, queries.FullWidth, queries.Sticky = true, true, true

	columns := []column{
		{
			ColumnMeta: queries,
			value: func(r *deadlockPatternRow) any {
				if r.pattern == nil {
					return r.notice
				}
				return r.pattern.text()
			},
		},
		{
			ColumnMeta: countColumnMeta("Deadlocks", "Deadlocks in the timeframe with these queries and objects"),
			value:      pattern(func(p *deadlockPattern) any { return p.deadlocks }),
		},
		{
			ColumnMeta: countColumnMeta("Victims", "Sessions chosen as deadlock victims"),
			value:      pattern(func(p *deadlockPattern) any { return p.victims }),
		},
		{
			ColumnMeta: timeColumnMeta("First", "The first of these deadlocks in the timeframe"),
			value: func(r *deadlockPatternRow) any {
				if r.pattern == nil {
					return optionalTime(r.at)
				}
				return optionalTime(r.pattern.first)
			},
		},
		{
			ColumnMeta: timeColumnMeta("Last", "The last of these deadlocks in the timeframe"),
			value:      pattern(func(p *deadlockPattern) any { return optionalTime(p.last) }),
		},
		{
			ColumnMeta: textColumnMeta("Objects", "Tables and other objects that the sessions waited for"),
			value:      pattern(func(p *deadlockPattern) any { return optional(p.objects()) }),
		},
		{
			ColumnMeta: textColumnMeta("Databases", "Recorded database names or Database ID N when the name is missing"),
			value:      pattern(func(p *deadlockPattern) any { return optional(p.databases.String()) }),
		},
		{
			ColumnMeta: textColumnMeta("Applications", "Applications of all sessions"),
			value:      pattern(func(p *deadlockPattern) any { return optional(p.applications.String()) }),
		},
		{
			ColumnMeta: textColumnMeta("Victim Applications", "Applications of the sessions chosen as deadlock victims"),
			value:      pattern(func(p *deadlockPattern) any { return optional(p.victimApplications.String()) }),
		},
		{
			ColumnMeta: keyColumnMeta("Pattern", "Identifies these queries and objects. The list of deadlocks has the same value."),
			value:      func(r *deadlockPatternRow) any { return r.id },
		},
	}
	for i := range columns {
		columns[i].Visible = true
	}
	return columns
}()

// isPermissionError reports whether a grant or a database user is missing. For a login without a user in the database,
// the data views of Query Store return error 297, and catalog views such as sys.database_query_store_options return 916.
func isPermissionError(err error) bool {
	var sqlErr mssqlDriver.Error
	if errors.As(err, &sqlErr) {
		switch sqlErr.Number {
		case 229, 297, 916:
			return true
		}
		if permissionMessage := strings.ToLower(sqlErr.Message); permissionMessage != "" {
			if strings.Contains(permissionMessage, "view server state") ||
				strings.Contains(permissionMessage, "permission") ||
				strings.Contains(permissionMessage, "denied") {
				return true
			}
		}
	}

	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "view server state") ||
		strings.Contains(msg, "permission") ||
		strings.Contains(msg, "denied")
}

func (s ServerInfo) deadlockPermissionMessage() string {
	permission := s.serverStatePermission()
	return fmt.Sprintf("deadlock-info requires %s permission. Grant with: GRANT %s TO [netdata_user];", permission, permission)
}
