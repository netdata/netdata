// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	errorInfoMethodID = "error-info"
	errorInfoHelp     = "Errors that SQL Server Extended Events recorded in the selected timeframe, the newest first. " +
		"A command that the client gives up on at its own timeout causes no error in SQL Server. " +
		"WARNING: Messages and query text may contain unmasked literals (potential PII)."
)

func errorInfoFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             errorInfoMethodID,
		Name:           "Error Info",
		UpdateEvery:    10,
		Help:           errorInfoHelp,
		RequireCloud:   true,
		RawRequest:     true,
		ManagedInfo:    true,
		HasHistory:     true,
		AcceptedParams: []string{funcapi.ParamAfter, funcapi.ParamBefore},
		RequiredParams: []funcapi.ParamConfig{},
	}
}

// funcErrorInfo shows the errors that SQL Server recorded.
type funcErrorInfo struct {
	router *router
}

func newFuncErrorInfo(r *router) *funcErrorInfo {
	return &funcErrorInfo{
		router: r,
	}
}

var _ funcapi.RawMethodHandler = (*funcErrorInfo)(nil)

// MethodParams and Handle serve structured requests only; HandleRaw answers for this method.
func (f *funcErrorInfo) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	return nil, fmt.Errorf("method %s takes raw requests", method)
}

func (f *funcErrorInfo) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

func (f *funcErrorInfo) Cleanup(context.Context) {}

func (f *funcErrorInfo) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	r := f.router
	if r.cfg.ErrorInfo.Disabled {
		return funcapi.UnavailableResponse("error-info function has been disabled in configuration")
	}
	if req.Info {
		return &funcapi.FunctionResponse{
			Status: 200,
		}
	}
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return funcapi.ErrorResponse(400, "%s", err)
	}
	after, before, err := recordedTimeRange(params, time.Now())
	if err != nil {
		return funcapi.ErrorResponse(400, "%s", err)
	}

	timeout := r.cfg.errorInfoTimeout()
	queryCtx, cancel := context.WithTimeout(ctx, timeout.value)
	defer cancel()

	var history *errorHistory
	var failure *funcapi.FunctionResponse
	err = r.deps.WithFunctionConnection(queryCtx, func(db Queryer, server ServerInfo) {
		reader := &errorReader{
			db:            db,
			server:        server,
			log:           r.log,
			sessionName:   r.cfg.errorInfoSessionName(),
			useRingBuffer: r.cfg.ErrorInfo.UseRingBuffer,
			after:         after,
			before:        before,
		}
		var readErr error
		history, readErr = reader.read(queryCtx)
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
	return errorInfoResponse(history)
}

func errorInfoResponse(history *errorHistory) *funcapi.FunctionResponse {
	columns, data := buildTable(errorInfoColumns, history.rows(), func(row *errorInfoRow) string {
		if row.notice != nil {
			return row.notice.severity()
		}
		return deadlockDefaultSeverity
	})
	response := &funcapi.FunctionResponse{
		Status:  200,
		Help:    errorInfoHelp,
		Columns: columns,
		// Without a default sort column the dashboard keeps this order, with the notices first.
		Data:    data,
		GroupBy: errorInfoGroupBy,
	}
	if len(data) == 0 {
		response.Message = "SQL Server recorded no error in this timeframe."
	}
	return response
}

func (f *funcErrorInfo) errorResponse(
	ctx context.Context,
	timeout mssqlFunctionTimeout,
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
		return funcapi.ErrorResponse(403, "%s", f.router.cfg.errorInfoPermissionMessage(server))
	}
	f.router.log.Warningf("error-info: query failed: %v", err)
	return funcapi.ErrorResponse(500, "error-info query failed: %v", err)
}

func (c FunctionsConfig) errorInfoPermissionMessage(server ServerInfo) string {
	permission := server.serverStatePermission()
	if server.AzureSQLDatabase && c.ErrorInfo.UseRingBuffer {
		permission = "VIEW DATABASE STATE"
	}
	return fmt.Sprintf(
		"error-info requires %s permission. Grant with: GRANT %s TO [netdata_user];",
		permission,
		permission,
	)
}

// errorInfoRow is an error, or a notice.
type errorInfoRow struct {
	*reportedError
	notice *historyNotice
}

func (h *errorHistory) rows() []*errorInfoRow {
	notices := h.notices()
	rows := make([]*errorInfoRow, 0, len(notices)+len(h.errors))
	for i := range notices {
		rows = append(rows, &errorInfoRow{
			notice: &notices[i],
		})
	}
	for _, e := range h.errors {
		rows = append(rows, &errorInfoRow{
			reportedError: e,
		})
	}
	return rows
}

// notices are what the reader of the list must know. They come first.
func (h *errorHistory) notices() []historyNotice {
	var notices []historyNotice
	if h.health {
		notices = append(notices, historyNotice{
			text: strings.TrimSpace(h.fallback + " This result comes from system_health, which records only errors of " +
				"severity 20 and higher and a few others."),
		})
	}
	if len(h.missing) > 0 {
		notices = append(notices, historyNotice{
			text: "This event session does not record " + joinNames(h.missing) + ". Run the upgrade command on the " +
				"integration page.",
			info: true,
		})
	}
	notices = append(notices, gapNotices(h.gaps)...)
	if h.unreadable > 0 {
		notices = append(notices, historyNotice{
			name: "May be incomplete",
			text: fmt.Sprintf("Netdata could not read %s.", counted(h.unreadable, "error record")),
		})
	}
	if h.more && len(h.errors) > 0 {
		// The exclusive upper bound accepts whole seconds. Include the last second again unless that
		// would repeat the entire list.
		last := h.errors[len(h.errors)-1].at.Truncate(time.Second)
		before := last.Add(time.Second)
		hint := "End the next timeframe at this time to include older errors. The lists may overlap by one second."
		if h.errors[0].at.Before(before) {
			before = last
			hint = "These errors fill the list in one second. Other errors in that second cannot be shown. " +
				"End the next timeframe at this time to see earlier seconds."
		}
		notices = append(notices, historyNotice{
			name: "More errors",
			at:   before,
			text: fmt.Sprintf("The list shows the newest %s. %s", counted(len(h.errors), "error"), hint),
		})
	}
	return notices
}

// joinNames returns a list such as "a, b and c".
func joinNames(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " and " + names[last]
}

var errorInfoGroupBy = func() map[string]funcapi.GroupByConfig {
	groups := make(map[string]funcapi.GroupByConfig)
	for _, name := range []string{"Error", "Application", "Login", "Database"} {
		groups[name] = funcapi.GroupByConfig{
			Name:    "Group by " + name,
			Columns: []string{name},
		}
	}
	return groups
}()

// errorInfoColumns are in display order.
var errorInfoColumns = func() []valueColumn[*errorInfoRow] {
	type column = valueColumn[*errorInfoRow]
	ofError := func(value func(*reportedError) any) func(*errorInfoRow) any {
		return func(r *errorInfoRow) any {
			if r.reportedError == nil {
				return nil
			}
			return value(r.reportedError)
		}
	}
	message := textColumnMeta("Message", "The text of the error, or a notice about the list")
	message.Filter = funcapi.FieldFilterNone
	message.FullWidth, message.Wrap = true, true
	number := countColumnMeta("Error", "SQL Server error number")
	number.Filter = funcapi.FieldFilterMultiselect
	number.Summary = funcapi.FieldSummaryCount
	query := queryColumnMeta("Query", "The text that the client sent, as SQL Server recorded it with the error")
	query.Wrap = true

	visible := []column{
		{
			ColumnMeta: timeColumnMeta("Time", "When the error occurred, by the clock of the server"),
			value: func(r *errorInfoRow) any {
				if r.notice != nil {
					return optionalTime(r.notice.at)
				}
				return optionalTime(r.at)
			},
		},
		{
			ColumnMeta: number,
			value:      ofError(func(e *reportedError) any { return e.number }),
		},
		{
			ColumnMeta: countColumnMeta(
				"Severity",
				"11 to 16 are errors that the user or the application can correct, from 17 on the server has a problem, "+
					"and from 20 on SQL Server ends the connection",
			),
			value: ofError(func(e *reportedError) any { return e.severity }),
		},
		{
			ColumnMeta: message,
			value: func(r *errorInfoRow) any {
				if r.notice != nil {
					return r.notice.String()
				}
				return optional(r.message)
			},
		},
		{
			ColumnMeta: textColumnMeta("Application", "Application name from the connection string"),
			value:      ofError(func(e *reportedError) any { return optional(e.application) }),
		},
		{
			ColumnMeta: textColumnMeta(
				"Login",
				"SQL Server login of the session. For a failed login, see the message.",
			),
			value: ofError(func(e *reportedError) any { return optional(e.login) }),
		},
		{
			ColumnMeta: textColumnMeta("Host", "Name of the client computer, as the client reports it"),
			value:      ofError(func(e *reportedError) any { return optional(e.host) }),
		},
		{
			ColumnMeta: textColumnMeta("Database", "Current database of the session"),
			value:      ofError(func(e *reportedError) any { return optional(e.database) }),
		},
		{
			ColumnMeta: query,
			value:      ofError(func(e *reportedError) any { return optional(e.query) }),
		},
	}
	for i := range visible {
		visible[i].Visible = true
	}
	return append(
		visible,
		column{
			ColumnMeta: countColumnMeta("State", "Tells apart the places in SQL Server that raise the same error"),
			value:      ofError(func(e *reportedError) any { return e.state }),
		},
		column{
			ColumnMeta: textColumnMeta("Query Hash", "Hash of the query pattern, the same as in Top Queries"),
			value:      ofError(func(e *reportedError) any { return optional(e.queryHash) }),
		},
	)
}()
