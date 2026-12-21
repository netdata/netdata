// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearchfunc

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	topQueriesMethodID      = "top-queries"
	topQueriesHelp          = "Running queries from Elasticsearch Tasks API"
	topQueriesDefaultSort   = "runningTime"
	topQueriesMaxTextLength = 4096

	tasksPath = "/_tasks"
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

// tasksQuery selects the running search tasks, with the descriptions that hold their queries.
func tasksQuery() url.Values {
	return url.Values{
		"actions":  {"*search"},
		"detailed": {"true"},
	}
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcTopQueries)(nil)

// funcTopQueries serves the top-queries Function from the running search tasks of the Tasks API.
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

	var resp tasksResponse
	if err := f.router.deps.GetJSON(ctx, tasksPath, tasksQuery(), &resp); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return funcapi.ErrorResponse(504, "query timed out")
		}
		return funcapi.ErrorResponse(500, "tasks query failed: %v", err)
	}

	rows := resp.rows()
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
		resp.Message = "No running search tasks found."
	}
	return resp
}

// tasksResponse is the reply of the Tasks API: the running tasks, by node ID.
type tasksResponse struct {
	Nodes map[string]struct {
		Name  string          `json:"name"`
		Tasks map[string]task `json:"tasks"`
	} `json:"nodes"`
}

type task struct {
	Action             string `json:"action"`
	Type               string `json:"type"`
	Description        string `json:"description"`
	StartTimeInMillis  int64  `json:"start_time_in_millis"`
	RunningTimeInNanos int64  `json:"running_time_in_nanos"`
	Cancellable        bool   `json:"cancellable"`
	Cancelled          bool   `json:"cancelled"`
}

func (r tasksResponse) rows() []topQueriesRow {
	var rows []topQueriesRow
	for nodeID, node := range r.Nodes {
		for taskID, t := range node.Tasks {
			rows = append(rows, topQueriesRow{
				taskID:      taskID,
				nodeID:      nodeID,
				nodeName:    node.Name,
				action:      t.Action,
				taskType:    t.Type,
				description: t.Description,
				startTime:   time.UnixMilli(t.StartTimeInMillis),
				runningTime: time.Duration(t.RunningTimeInNanos),
				cancellable: t.Cancellable,
				cancelled:   t.Cancelled,
			})
		}
	}
	return rows
}

// topQueriesRow is a running search task.
type topQueriesRow struct {
	taskID      string // "<node ID>:<task number>"
	nodeID      string
	nodeName    string
	action      string
	taskType    string
	description string
	startTime   time.Time
	runningTime time.Duration
	cancellable bool
	cancelled   bool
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
	case "taskId":
		return r.taskID
	case "node":
		return r.nodeID
	case "nodeName":
		return r.nodeName
	case "action":
		return r.action
	case "type":
		return r.taskType
	case "description":
		return strmutil.TruncateText(r.description, topQueriesMaxTextLength)
	case "startTime":
		return r.startTime.Format(time.RFC3339Nano)
	case "runningTime":
		return float64(r.runningTime) / float64(time.Millisecond)
	case "cancellable":
		return r.cancellable
	case "cancelled":
		return r.cancelled
	}
	return nil
}

// topQueriesOrder returns the descending order by a sort column, by running time for any other column.
func topQueriesOrder(column string) func(a, b topQueriesRow) int {
	switch column {
	case "startTime":
		return func(a, b topQueriesRow) int { return b.startTime.Compare(a.startTime) }
	case "taskId":
		return compareTaskIDs
	default:
		return func(a, b topQueriesRow) int { return cmp.Compare(b.runningTime, a.runningTime) }
	}
}

// compareTaskIDs orders rows by task number, descending; by task ID text when either ID has no number.
func compareTaskIDs(a, b topQueriesRow) int {
	an, aok := taskNumber(a.taskID)
	bn, bok := taskNumber(b.taskID)
	if aok && bok {
		return cmp.Compare(bn, an)
	}
	return cmp.Compare(b.taskID, a.taskID)
}

// taskNumber returns the number of a "<node ID>:<task number>" task ID.
func taskNumber(taskID string) (int64, bool) {
	if i := strings.LastIndex(taskID, ":"); i != -1 {
		taskID = taskID[i+1:]
	}
	n, err := strconv.ParseInt(taskID, 10, 64)
	return n, err == nil
}
