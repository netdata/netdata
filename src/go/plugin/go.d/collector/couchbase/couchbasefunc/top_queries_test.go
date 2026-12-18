// SPDX-License-Identifier: GPL-3.0-or-later

package couchbasefunc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestMethods(t *testing.T) {
	methods := Methods()
	require.Len(t, methods, 1)
	assert.Equal(t, topQueriesMethodID, methods[0].ID)
	require.Len(t, methods[0].RequiredParams, 1)
	assertSortParam(t, methods[0].RequiredParams[0])
}

func TestFuncTopQueries_MethodParams(t *testing.T) {
	params, err := NewRouter(&fakeDeps{}, FunctionsConfig{}).MethodParams(t.Context(), topQueriesMethodID)
	require.NoError(t, err)
	require.Len(t, params, 1)
	assertSortParam(t, params[0])

	deps := &fakeDeps{}
	_, err = NewRouter(deps, FunctionsConfig{
		TopQueries: TopQueriesConfig{
			Disabled: true,
		},
	}).MethodParams(t.Context(), topQueriesMethodID)
	assert.ErrorContains(t, err, "disabled in configuration")
	assert.Zero(t, deps.calls)
}

func TestFuncTopQueries_Handle(t *testing.T) {
	const requests = `[
		{"requestId":"a","elapsedTime":"1.5ms","serviceTime":"3ms","resultCount":1,"requestTime":"2026-12-18T10:00:02Z"},
		{"requestId":"b","elapsedTime":"2s","serviceTime":"1ms","resultCount":30,"requestTime":"2026-12-18T10:00:01Z"},
		{"requestId":"c","elapsedTime":"20ms","serviceTime":"2ms","resultCount":2,"requestTime":"2026-12-18T10:00:03Z"}
	]`

	tests := map[string]struct {
		sort  string
		limit int

		wantIDs []string
	}{
		"default sort by elapsed time": {
			wantIDs: []string{"b", "c", "a"},
		},
		"service time": {
			sort:    "serviceTime",
			wantIDs: []string{"a", "c", "b"},
		},
		"request time": {
			sort:    "requestTime",
			wantIDs: []string{"c", "a", "b"},
		},
		"result count": {
			sort:    "resultCount",
			wantIDs: []string{"b", "c", "a"},
		},
		"request ID": {
			sort:    "requestId",
			wantIDs: []string{"c", "b", "a"},
		},
		"unknown column sorts by elapsed time": {
			sort:    "statement",
			wantIDs: []string{"b", "c", "a"},
		},
		"limit keeps the top rows": {
			sort:    "serviceTime",
			limit:   2,
			wantIDs: []string{"a", "c"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			deps := &fakeDeps{
				response: `{"status":"success","results":` + requests + `}`,
			}
			cfg := FunctionsConfig{
				Timeout: confopt.Duration(time.Minute),
				TopQueries: TopQueriesConfig{
					Limit: test.limit,
				},
			}

			resp := NewRouter(deps, cfg).Handle(t.Context(), topQueriesMethodID, sortBy(test.sort))

			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, topQueriesStatement, deps.statement)
			assert.Equal(t, test.wantIDs, columnValues(t, resp, "requestId"))
			assert.Equal(t, topQueriesDefaultSort, resp.DefaultSortColumn)
			assert.Empty(t, resp.Message)
		})
	}
}

func TestFuncTopQueries_HandleRow(t *testing.T) {
	longStatement := strings.Repeat("x", topQueriesMaxTextLength+1)
	deps := &fakeDeps{
		response: `{"status":"success","results":[{
			"requestId":"a",
			"requestTime":"2026-12-18T10:00:00.123456789+02:00",
			"statement":"` + longStatement + `",
			"elapsedTime":"1.5ms",
			"serviceTime":"bad",
			"resultCount":3,
			"resultSize":1.9,
			"errorCount":1,
			"user":"app",
			"clientContextID":"ctx"
		},{
			"requestId":"b",
			"requestTime":"not a time"
		}]}`,
	}

	resp := NewRouter(deps, FunctionsConfig{
		Timeout: confopt.Duration(time.Minute),
	}).Handle(t.Context(), topQueriesMethodID, nil)

	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Equal(t, [][]any{
		{
			"a",
			"2026-12-18T10:00:00.123456789+02:00",
			longStatement[:topQueriesMaxTextLength-3] + "...",
			1.5,
			0.0,
			int64(3),
			int64(1),
			int64(1),
			int64(0),
			"app",
			"ctx",
		},
		{"b", "not a time", "", 0.0, 0.0, int64(0), int64(0), int64(0), int64(0), "", ""},
	}, resp.Data)
}

func TestFuncTopQueries_HandleEmpty(t *testing.T) {
	resp := NewRouter(&fakeDeps{
		response: `{"status":"success","results":[]}`,
	}, FunctionsConfig{
		Timeout: confopt.Duration(time.Minute),
	}).Handle(t.Context(), topQueriesMethodID, nil)

	require.Equal(t, 200, resp.Status)
	assert.Equal(t, [][]any{}, resp.Data)
	assert.Equal(t, "No completed requests found.", resp.Message)
}

func TestFuncTopQueries_HandleErrors(t *testing.T) {
	tests := map[string]struct {
		deps       *fakeDeps
		topQueries TopQueriesConfig

		wantStatus  int
		wantMessage string
	}{
		"disabled": {
			deps: &fakeDeps{},
			topQueries: TopQueriesConfig{
				Disabled: true,
			},
			wantStatus:  503,
			wantMessage: "top-queries function has been disabled in configuration",
		},
		"request fails": {
			deps: &fakeDeps{
				err: errors.New("HTTP status code 401"),
			},
			wantStatus:  500,
			wantMessage: "query failed: HTTP status code 401",
		},
		"statement fails": {
			deps: &fakeDeps{
				response: `{"status":"errors","errors":[{"code":13014,"msg":"User does not have credentials to run queries."}]}`,
			},
			wantStatus:  500,
			wantMessage: "User does not have credentials to run queries.",
		},
		"statement fails without a message": {
			deps: &fakeDeps{
				response: `{"status":"fatal"}`,
			},
			wantStatus:  500,
			wantMessage: "query failed",
		},
		"own timeout": {
			deps: &fakeDeps{
				block: true,
			},
			topQueries: TopQueriesConfig{
				Timeout: confopt.Duration(time.Millisecond),
			},
			wantStatus:  504,
			wantMessage: "query timed out",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			resp := NewRouter(test.deps, FunctionsConfig{
				Timeout:    confopt.Duration(time.Minute),
				TopQueries: test.topQueries,
			}).Handle(t.Context(), topQueriesMethodID, nil)

			assert.Equal(t, test.wantStatus, resp.Status)
			assert.Equal(t, test.wantMessage, resp.Message)
		})
	}

	t.Run("collector timeout", func(t *testing.T) {
		resp := NewRouter(&fakeDeps{
			block: true,
		}, FunctionsConfig{
			Timeout: confopt.Duration(time.Millisecond),
		}).Handle(t.Context(), topQueriesMethodID, nil)
		assert.Equal(t, 504, resp.Status)
	})
	t.Run("unknown method", func(t *testing.T) {
		h := NewRouter(&fakeDeps{}, FunctionsConfig{})
		assert.Equal(t, 404, h.Handle(t.Context(), "unknown", nil).Status)
		_, err := h.MethodParams(t.Context(), "unknown")
		assert.Error(t, err)
	})
}

// The page names the columns as the table headers do.
func TestMetadataDocumentsFunctions(t *testing.T) {
	metadata, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)

	columns := topQueriesColumnSet().BuildColumns()
	documented, err := collecttest.FunctionResponseColumns(&funcapi.FunctionResponse{
		Columns: columns,
	})
	require.NoError(t, err)
	for i, col := range documented {
		documented[i].Name = columns[col.Name].(map[string]any)["name"].(string)
	}

	method := Methods()[0]
	assert.NoError(t, collecttest.CheckMetadataFunctionsMatch(module.Functions, []collecttest.ImplementedFunction{{
		ID:         method.ID,
		PublicName: funcapi.FunctionName("couchbase", method),
		Parameters: method.RequiredParams,
		Columns:    documented,
	}}, true))
}

// fakeDeps is a Query service that answers every statement with the response.
type fakeDeps struct {
	response string
	err      error
	block    bool // the statement runs until its context ends

	calls     int
	statement string
}

func (d *fakeDeps) Query(ctx context.Context, statement string, dest any) error {
	d.calls++
	d.statement = statement
	if d.block {
		<-ctx.Done()
		return ctx.Err()
	}
	if d.err != nil {
		return d.err
	}
	return json.Unmarshal([]byte(d.response), dest)
}

func sortBy(column string) funcapi.ResolvedParams {
	if column == "" {
		return nil
	}
	return funcapi.ResolvedParams{
		"__sort": {
			IDs:     []string{column},
			Options: []funcapi.ParamOption{{ID: column, Column: column}},
		},
	}
}

func columnValues(t *testing.T, resp *funcapi.FunctionResponse, column string) []string {
	t.Helper()
	idx := slices.IndexFunc(topQueriesColumns, func(c topQueriesColumn) bool { return c.Name == column })
	require.GreaterOrEqual(t, idx, 0)
	rows, ok := resp.Data.([][]any)
	require.True(t, ok)
	var values []string
	for _, row := range rows {
		values = append(values, row[idx].(string))
	}
	return values
}

func assertSortParam(t *testing.T, param funcapi.ParamConfig) {
	t.Helper()
	assert.Equal(t, "__sort", param.ID)
	defaults := slices.DeleteFunc(slices.Clone(param.Options), func(o funcapi.ParamOption) bool { return !o.Default })
	if assert.Len(t, defaults, 1, "default sort options") {
		assert.Equal(t, topQueriesDefaultSort, defaults[0].ID)
	}
}
