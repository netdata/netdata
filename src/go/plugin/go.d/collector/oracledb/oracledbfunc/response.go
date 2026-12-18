// SPDX-License-Identifier: GPL-3.0-or-later

package oracledbfunc

import (
	"context"
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const queryTextWarning = ". WARNING: Query text may contain unmasked literals (potential PII)."

// tableResponse is the response with the rows of a Function. An empty table carries emptyMessage and no query text
// warning.
func tableResponse(cols []queryColumn, data [][]any, sortColumn, help, emptyMessage string) *funcapi.FunctionResponse {
	resp := &funcapi.FunctionResponse{
		Status:            200,
		Help:              help + queryTextWarning,
		Columns:           columnSet(cols).BuildColumns(),
		Data:              data,
		DefaultSortColumn: sortColumn,
		RequiredParams:    []funcapi.ParamConfig{funcapi.BuildSortParam(cols)},
	}
	if len(data) == 0 {
		resp.Message = emptyMessage
		resp.Help = help
		resp.Data = [][]any{}
	}
	return resp
}

// queryErrorResponse is the response to a Function query that failed to run.
func queryErrorResponse(queryCtx context.Context, function string, err error) *funcapi.FunctionResponse {
	if errors.Is(queryCtx.Err(), context.DeadlineExceeded) {
		return funcapi.ErrorResponse(504, "query timed out")
	}
	return funcapi.InternalErrorResponse("%s query failed: %v", function, err)
}
