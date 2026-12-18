// SPDX-License-Identifier: GPL-3.0-or-later

package couchbasefunc

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	topQueriesMethodID      = "top-queries"
	topQueriesHelp          = "Top N1QL requests from system:completed_requests"
	topQueriesDefaultSort   = "elapsedTime"
	topQueriesMaxTextLength = 4096

	// topQueriesStatement reads every request the keyspace keeps; the handler sorts and limits them.
	topQueriesStatement = "SELECT cr.requestId, cr.requestTime, cr.statement, cr.elapsedTime, cr.serviceTime, " +
		"cr.resultCount, cr.resultSize, cr.errorCount, cr.warningCount, cr.users AS `user`, cr.clientContextID " +
		"FROM system:completed_requests AS cr"
)

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             topQueriesMethodID,
		Name:           "Top Queries",
		UpdateEvery:    10,
		Help:           topQueriesHelp,
		RequireCloud:   true,
		RequiredParams: topQueriesParams(),
	}
}

func topQueriesParams() []funcapi.ParamConfig {
	return []funcapi.ParamConfig{funcapi.BuildSortParam(topQueriesColumns)}
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcTopQueries)(nil)

// funcTopQueries serves the top-queries Function from the system:completed_requests keyspace.
type funcTopQueries struct {
	router *router
}

func newFuncTopQueries(r *router) *funcTopQueries {
	return &funcTopQueries{
		router: r,
	}
}

// MethodParams implements funcapi.MethodHandler.
func (f *funcTopQueries) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	if f.router.cfg.TopQueries.Disabled {
		return nil, errors.New("top-queries function disabled in configuration")
	}
	return topQueriesParams(), nil
}

// Handle implements funcapi.MethodHandler.
func (f *funcTopQueries) Handle(
	ctx context.Context,
	_ string,
	params funcapi.ResolvedParams,
) *funcapi.FunctionResponse {
	cfg := f.router.cfg
	if cfg.TopQueries.Disabled {
		return funcapi.UnavailableResponse("top-queries function has been disabled in configuration")
	}

	ctx, cancel := context.WithTimeout(ctx, cfg.topQueriesTimeout())
	defer cancel()

	var resp queryResponse
	if err := f.router.deps.Query(ctx, topQueriesStatement, &resp); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return funcapi.ErrorResponse(504, "query timed out")
		}
		return funcapi.ErrorResponse(500, "query failed: %v", err)
	}
	if err := resp.err(); err != nil {
		return funcapi.ErrorResponse(500, "%v", err)
	}

	rows := make([]topQueriesRow, 0, len(resp.Results))
	for _, req := range resp.Results {
		rows = append(rows, newTopQueriesRow(req))
	}
	slices.SortFunc(rows, topQueriesOrder(params.Column("__sort")))
	rows = rows[:min(len(rows), cfg.topQueriesLimit())]

	return newTopQueriesResponse(rows)
}

// Cleanup implements funcapi.MethodHandler.
func (f *funcTopQueries) Cleanup(context.Context) {}

func newTopQueriesResponse(rows []topQueriesRow) *funcapi.FunctionResponse {
	data := make([][]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, row.cells())
	}
	columns := topQueriesColumnSet()
	resp := &funcapi.FunctionResponse{
		Status:            200,
		Help:              topQueriesHelp,
		Columns:           columns.BuildColumns(),
		Data:              data,
		DefaultSortColumn: topQueriesDefaultSort,
		RequiredParams:    topQueriesParams(),
		ChartingConfig:    columns.BuildCharting(),
	}
	if len(data) == 0 {
		resp.Message = "No completed requests found."
	}
	return resp
}

// queryResponse is the reply of the Query service to topQueriesStatement.
type queryResponse struct {
	Status  string             `json:"status"`
	Results []completedRequest `json:"results"`
	Errors  []queryError       `json:"errors"`
}

type queryError struct {
	Message string `json:"msg"`
}

// err returns the first error the Query service reports, or nil when the statement succeeded.
func (r queryResponse) err() error {
	if strings.EqualFold(r.Status, "success") {
		return nil
	}
	if len(r.Errors) > 0 && r.Errors[0].Message != "" {
		return errors.New(r.Errors[0].Message)
	}
	return errors.New("query failed")
}

// completedRequest is one request of the system:completed_requests keyspace.
type completedRequest struct {
	RequestID       string      `json:"requestId"`
	RequestTime     string      `json:"requestTime"`
	Statement       string      `json:"statement"`
	ElapsedTime     string      `json:"elapsedTime"`
	ServiceTime     string      `json:"serviceTime"`
	ResultCount     json.Number `json:"resultCount"`
	ResultSize      json.Number `json:"resultSize"`
	ErrorCount      json.Number `json:"errorCount"`
	WarningCount    json.Number `json:"warningCount"`
	User            string      `json:"user"`
	ClientContextID string      `json:"clientContextID"`
}

// topQueriesRow is a completed request with parsed times and counts.
type topQueriesRow struct {
	requestID       string
	requestTime     time.Time // zero when requestTimeText is not an RFC 3339 time
	requestTimeText string
	statement       string
	elapsedMs       float64
	serviceMs       float64
	resultCount     int64
	resultSize      int64
	errorCount      int64
	warningCount    int64
	user            string
	clientContextID string
}

func newTopQueriesRow(req completedRequest) topQueriesRow {
	return topQueriesRow{
		requestID:       req.RequestID,
		requestTime:     parseRequestTime(req.RequestTime),
		requestTimeText: req.RequestTime,
		statement:       req.Statement,
		elapsedMs:       parseDurationMs(req.ElapsedTime),
		serviceMs:       parseDurationMs(req.ServiceTime),
		resultCount:     parseCount(req.ResultCount),
		resultSize:      parseCount(req.ResultSize),
		errorCount:      parseCount(req.ErrorCount),
		warningCount:    parseCount(req.WarningCount),
		user:            req.User,
		clientContextID: req.ClientContextID,
	}
}

// cells returns the values of the row in the order of topQueriesColumns.
func (r topQueriesRow) cells() []any {
	cells := make([]any, len(topQueriesColumns))
	for i, col := range topQueriesColumns {
		cells[i] = r.cell(col.Name)
	}
	return cells
}

func (r topQueriesRow) cell(column string) any {
	switch column {
	case "requestId":
		return r.requestID
	case "requestTime":
		if r.requestTime.IsZero() {
			return r.requestTimeText
		}
		return r.requestTime.Format(time.RFC3339Nano)
	case "statement":
		return strmutil.TruncateText(r.statement, topQueriesMaxTextLength)
	case "elapsedTime":
		return r.elapsedMs
	case "serviceTime":
		return r.serviceMs
	case "resultCount":
		return r.resultCount
	case "resultSize":
		return r.resultSize
	case "errorCount":
		return r.errorCount
	case "warningCount":
		return r.warningCount
	case "user":
		return r.user
	case "clientContextID":
		return r.clientContextID
	}
	return nil
}

// topQueriesOrder returns the descending order by a sort column, by elapsed time for any other column.
func topQueriesOrder(column string) func(a, b topQueriesRow) int {
	switch column {
	case "serviceTime":
		return func(a, b topQueriesRow) int { return cmp.Compare(b.serviceMs, a.serviceMs) }
	case "requestTime":
		return func(a, b topQueriesRow) int { return b.requestTime.Compare(a.requestTime) }
	case "resultCount":
		return func(a, b topQueriesRow) int { return cmp.Compare(b.resultCount, a.resultCount) }
	case "requestId":
		return func(a, b topQueriesRow) int { return cmp.Compare(b.requestID, a.requestID) }
	default:
		return func(a, b topQueriesRow) int { return cmp.Compare(b.elapsedMs, a.elapsedMs) }
	}
}

func parseRequestTime(text string) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, text); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, text); err == nil {
		return t
	}
	return time.Time{}
}

// parseDurationMs converts a Go duration string, as the Query service writes it, to milliseconds; 0 if it is not one.
func parseDurationMs(text string) float64 {
	d, err := time.ParseDuration(text)
	if err != nil {
		return 0
	}
	return float64(d) / float64(time.Millisecond)
}

// parseCount returns a JSON number as an integer, truncating a fraction; 0 when it is absent.
func parseCount(n json.Number) int64 {
	if i, err := n.Int64(); err == nil {
		return i
	}
	if f, err := n.Float64(); err == nil {
		return int64(f)
	}
	return 0
}
