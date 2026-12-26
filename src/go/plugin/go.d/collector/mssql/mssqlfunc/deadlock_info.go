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

	paramDeadlockView    = "view"
	deadlockViewList     = "deadlocks"
	deadlockViewPatterns = "patterns"
	deadlockPatternLimit = 500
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
			failure = f.errorResponse(queryCtx, timeout, db, server, readErr)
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
	db Queryer,
	server ServerInfo,
	err error,
) *funcapi.FunctionResponse {
	if response := timeout.contextError(ctx, err); response != nil {
		return response
	}
	if _, ok := errors.AsType[eventsUnavailable](err); ok {
		return funcapi.UnavailableResponse(err.Error())
	}
	if isPermissionError(err) {
		return timeout.refusedResponse(ctx, db, server, server.serverStatePermission(), err)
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
	after, before, err := recordedTimeRange(params, now)
	if err != nil {
		return deadlockQuery{}, err
	}
	return deadlockQuery{
		view:   view,
		after:  after,
		before: before,
	}, nil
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

// notices are what the reader of the list must know. They come first.
func (h *deadlockHistory) notices() []historyNotice {
	notices := gapNotices(h.gaps)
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
			notice:   notice.String(),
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
