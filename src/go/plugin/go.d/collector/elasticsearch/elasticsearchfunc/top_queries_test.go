// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearchfunc

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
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

	_, err = NewRouter(&fakeDeps{}, FunctionsConfig{
		TopQueries: TopQueriesConfig{
			Disabled: true,
		},
	}).MethodParams(t.Context(), topQueriesMethodID)
	assert.ErrorContains(t, err, "disabled in configuration")
}

func TestFuncTopQueries_Handle(t *testing.T) {
	const tasks = `{"nodes":{
		"n1":{"name":"node-1","tasks":{
			"n1:2":{"start_time_in_millis":3000,"running_time_in_nanos":2500000},
			"n1:10":{"start_time_in_millis":1000,"running_time_in_nanos":1000000}
		}},
		"n2":{"name":"node-2","tasks":{
			"n2:7":{"start_time_in_millis":2000,"running_time_in_nanos":9000000}
		}}
	}}`

	tests := map[string]struct {
		sort  string
		limit int

		wantIDs []string
	}{
		"default sort by running time": {
			wantIDs: []string{"n2:7", "n1:2", "n1:10"},
		},
		"start time": {
			sort:    "startTime",
			wantIDs: []string{"n1:2", "n2:7", "n1:10"},
		},
		"task ID by task number": {
			sort:    "taskId",
			wantIDs: []string{"n1:10", "n2:7", "n1:2"},
		},
		"unknown column sorts by running time": {
			sort:    "description",
			wantIDs: []string{"n2:7", "n1:2", "n1:10"},
		},
		"limit keeps the top rows": {
			sort:    "startTime",
			limit:   2,
			wantIDs: []string{"n1:2", "n2:7"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			deps := &fakeDeps{
				response: tasks,
			}
			cfg := FunctionsConfig{
				Timeout: confopt.Duration(time.Minute),
				TopQueries: TopQueriesConfig{
					Limit: test.limit,
				},
			}

			resp := NewRouter(deps, cfg).Handle(t.Context(), topQueriesMethodID, sortBy(test.sort))

			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, "/_tasks", deps.path)
			assert.Equal(t, url.Values{
				"actions":  {"*search"},
				"detailed": {"true"},
			}, deps.query)
			assert.Equal(t, test.wantIDs, columnValues(t, resp, "taskId"))
			assert.Equal(t, topQueriesDefaultSort, resp.DefaultSortColumn)
			assert.Empty(t, resp.Message)
		})
	}
}

func TestFuncTopQueries_HandleTaskIDsWithoutNumbers(t *testing.T) {
	deps := &fakeDeps{
		response: `{"nodes":{"n":{"tasks":{"n:a":{},"n:b":{}}}}}`,
	}

	resp := NewRouter(deps, FunctionsConfig{
		Timeout: confopt.Duration(time.Minute),
	}).Handle(t.Context(), topQueriesMethodID, sortBy("taskId"))

	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Equal(t, []string{"n:b", "n:a"}, columnValues(t, resp, "taskId"))
}

func TestFuncTopQueries_HandleRow(t *testing.T) {
	longDescription := strings.Repeat("x", topQueriesMaxTextLength+1)
	deps := &fakeDeps{
		response: `{"nodes":{"n1":{"name":"node-1","tasks":{"n1:2":{
			"action":"indices:data/read/search",
			"type":"transport",
			"description":"` + longDescription + `",
			"start_time_in_millis":1766311200123,
			"running_time_in_nanos":2500000,
			"cancellable":true,
			"cancelled":false
		}}}}}`,
	}

	resp := NewRouter(deps, FunctionsConfig{
		Timeout: confopt.Duration(time.Minute),
	}).Handle(t.Context(), topQueriesMethodID, nil)

	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Equal(t, [][]any{{
		"n1:2",
		"n1",
		"node-1",
		"indices:data/read/search",
		"transport",
		longDescription[:topQueriesMaxTextLength-3] + "...",
		time.UnixMilli(1766311200123).Format(time.RFC3339Nano),
		2.5,
		true,
		false,
	}}, resp.Data)
}

func TestFuncTopQueries_HandleEmpty(t *testing.T) {
	resp := NewRouter(&fakeDeps{
		response: `{"nodes":{}}`,
	}, FunctionsConfig{
		Timeout: confopt.Duration(time.Minute),
	}).Handle(t.Context(), topQueriesMethodID, nil)

	require.Equal(t, 200, resp.Status)
	assert.Equal(t, [][]any{}, resp.Data)
	assert.Equal(t, "No running search tasks found.", resp.Message)
}

func TestFuncTopQueries_HandleErrors(t *testing.T) {
	tests := map[string]struct {
		deps       *fakeDeps
		topQueries TopQueriesConfig

		wantStatus  int
		wantMessage string
		wantCalls   int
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
				err: errors.New("HTTP status code 403"),
			},
			wantStatus:  500,
			wantMessage: "tasks query failed: HTTP status code 403",
			wantCalls:   1,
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
			wantCalls:   1,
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
			assert.Equal(t, test.wantCalls, test.deps.calls)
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

// fakeDeps is a cluster that answers every request with the response.
type fakeDeps struct {
	response string
	err      error
	block    bool // the request runs until its context ends

	calls int
	path  string
	query url.Values
}

func (d *fakeDeps) GetJSON(ctx context.Context, path string, query url.Values, dest any) error {
	d.calls++
	d.path = path
	d.query = query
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
