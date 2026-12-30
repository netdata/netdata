// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

// paramServer selects the mssql job whose history a Function reads.
const paramServer = "server"

// Values of a filter that are not about one query or application. The IDs of those never look like these.
const (
	filterAll = "all"
	// filterNone selects nothing. The dashboard offers a link on every row, and a link without a value opens all.
	filterNone = "none"
	// filterChoices is the number of queries or applications that a filter offers.
	filterChoices = 50
)

const (
	// groupRows is the number of rows that add up the time of many sessions. The others are in one more row.
	groupRows    = 200
	otherRowID   = "other"
	otherRowName = "[other]"

	unknownValue = "[not known]" // the name of an empty value
)

// HistoryMethods returns the Functions over the stored sessions. They belong to the module and not to a job, so they
// answer while a job or its server is down.
func HistoryMethods(available func() bool) []funcapi.FunctionConfig {
	methods := []funcapi.FunctionConfig{
		blockingHistoryFunctionConfig(),
		sessionHistoryFunctionConfig(),
		queryWaitsFunctionConfig(),
	}
	for i := range methods {
		methods[i].FunctionName = "mssql:" + methods[i].ID
		methods[i].UpdateEvery = cmp.Or(methods[i].UpdateEvery, 10)
		methods[i].RequireCloud = true
		methods[i].RawRequest = true
		methods[i].Available = available
	}
	return methods
}

// historyHandler does not close the store. The process service owns it and closes it after all jobs stop.
type historyHandler struct {
	rawFunction
	store *sessionhistory.Store
}

// NewHistoryHandler answers the requests for HistoryMethods.
func NewHistoryHandler(store *sessionhistory.Store) funcapi.MethodHandler {
	return &historyHandler{
		store: store,
	}
}

var _ funcapi.RawMethodHandler = (*historyHandler)(nil)

func (h *historyHandler) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	// The Agent passes the command and JSON payload separately. Either can
	// request discovery, which must never return the recorded statements.
	if !req.Info && len(req.Payload) > 0 {
		var payload struct {
			Info bool `json:"info"`
		}
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return funcapi.ErrorResponse(400, "invalid history request: %v", err)
		}
		req.Info = payload.Info
	}
	var respond func(context.Context, historyRequest) *funcapi.FunctionResponse
	switch req.Method {
	case blockingHistoryMethodID:
		respond = blockingHistory
	case sessionHistoryMethodID:
		respond = sessionHistory
	case queryWaitsMethodID:
		respond = queryWaits
	default:
		return funcapi.NotFoundResponse(req.Method)
	}
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return funcapi.ErrorResponse(400, "%s", err)
	}
	stream, selector, failed := h.selectStream(req, params)
	if failed != nil {
		return failed
	}
	return respond(ctx, historyRequest{
		RawMethodRequest: req,
		params:           params,
		stream:           stream,
		selector:         selector,
	})
}

// historyRequest is a request with the history that it asks for.
type historyRequest struct {
	funcapi.RawMethodRequest
	params   funcapi.RawParams
	stream   *sessionhistory.Stream
	selector funcapi.ParamConfig // of all histories
}

// selectStream returns the history that the request asks for, or the first one, and the selector of all of them.
// The response is not nil when there is no such history.
func (h *historyHandler) selectStream(
	req funcapi.RawMethodRequest,
	params funcapi.RawParams,
) (*sessionhistory.Stream, funcapi.ParamConfig, *funcapi.FunctionResponse) {
	selector := funcapi.ParamConfig{
		ID:              paramServer,
		Name:            "Server",
		Help:            "The mssql job whose history to show. A removed job stays here until its history expires.",
		UniqueView:      true,
		UnsetOnNotFound: true,
	}
	streams, err := h.store.Streams()
	if err != nil {
		return nil, selector, funcapi.ErrorResponse(500, "cannot read the session history: %v", err)
	}
	if len(streams) == 0 {
		message := "There is no session history yet. Turn it on with functions.session_history.enabled in an mssql job."
		if req.Method == queryWaitsMethodID {
			message += " It starts when you turn it on. Until then, the chart \"Active sessions by what they do\" " +
				"(mssql.active_sessions) shows what sessions wait for, but not in which queries."
		}
		return nil, selector, funcapi.UnavailableResponse(message)
	}
	for _, stream := range streams {
		selector.Options = append(selector.Options, funcapi.ParamOption{
			ID:   stream.Job,
			Name: stream.Job,
		})
	}
	selector.Options[0].Default = true

	job, err := params.String(paramServer)
	if err != nil {
		return nil, selector, funcapi.ErrorResponse(400, "%s", err)
	}
	if job == "" || req.Info {
		return streams[0], selector, nil // the first request of the dashboard has no selection
	}
	i := slices.IndexFunc(streams, func(s *sessionhistory.Stream) bool { return s.Job == job })
	if i < 0 {
		return nil, selector, funcapi.ErrorResponse(404, "there is no session history for %q", job)
	}
	return streams[i], selector, nil
}

// historyReadError answers a request whose history could not be read. The context has the timeout.
func historyReadError(ctx context.Context, err error, timeout time.Duration) *funcapi.FunctionResponse {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return funcapi.ErrorResponse(504, "reading the history took longer than %s. Select a shorter timeframe.", timeout)
	case ctx.Err() != nil:
		return funcapi.ErrorResponse(499, "query canceled")
	default:
		return funcapi.ErrorResponse(500, "cannot read the session history: %v", err)
	}
}

// addLinkColumn adds a column that only row links use, with a value for each row.
func addLinkColumn(columns map[string]any, data [][]any, name, description string, value func(row int) any) {
	columns[name] = linkColumn(len(columns), description)
	for i := range data {
		data[i] = append(data[i], value(i))
	}
}

// addSessionsLink returns a link to the sessions of each row in Session History, and adds the columns that it reads. The
// fields can be needed for some rows only: selected has those that count for a row, with their values.
func addSessionsLink(
	columns map[string]any,
	data [][]any,
	name, help string,
	fields []string,
	selected []map[string]string,
) funcapi.RowLink {
	link := funcapi.RowLink{
		Name:     name,
		Help:     help,
		Function: sessionHistoryFunction,
		Selections: []funcapi.RowLinkSelection{
			{
				Param:     paramServer,
				Selection: paramServer,
			},
		},
	}
	for _, field := range fields {
		column := "sessions:" + field
		addLinkColumn(columns, data, column, sessionHistoryFieldNames[field]+" of the sessions", func(row int) any {
			return optional(selected[row][field])
		})
		link.Selections = append(link.Selections, funcapi.RowLinkSelection{
			Param:  field,
			Column: column,
		})
	}
	return link
}
