// SPDX-License-Identifier: GPL-3.0-or-later

package mongofunc

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// The columns of a response depend on the server version and the page documents all of them, by the names the table
// shows, so the page is compared with the column definitions.
func TestMetadataDocumentsFunctions(t *testing.T) {
	data, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)

	columns, err := collecttest.FunctionResponseColumns(&funcapi.FunctionResponse{
		Columns: topQueriesColumnSet(topQueriesColumns).BuildColumns(),
	})
	require.NoError(t, err)
	for i := range columns {
		columns[i].Name = topQueriesColumns[i].Tooltip
	}

	method := topQueriesFunctionConfig()
	require.Equal(t, []funcapi.FunctionConfig{method}, Methods())
	// The page describes the sort options instead of listing them: they depend on the columns.
	method.RequiredParams[0].Options = nil

	assert.NoError(t, collecttest.CheckMetadataFunctionsMatch(module.Functions, []collecttest.ImplementedFunction{
		{
			ID:         method.ID,
			PublicName: funcapi.FunctionName("mongodb", method),
			Parameters: method.RequiredParams,
			Columns:    columns,
		},
	}, true))
}

func TestRouter_UnknownMethod(t *testing.T) {
	handler := newTestRouter(testDeps{}, testProfiler{}, FunctionsConfig{})

	_, err := handler.MethodParams(t.Context(), "unknown")
	assert.ErrorContains(t, err, "unknown method")
	assert.Equal(t, 404, handler.Handle(t.Context(), "unknown", nil).Status)
}

func TestTopQueries_Handle(t *testing.T) {
	// Each sort option below puts the operations of both databases in another order.
	app := testDatabase{
		operations: []profiledOperation{
			{Op: "a", Millis: 30, DocsExamined: 1, Timestamp: time.UnixMilli(2)},
			{Op: "b", Millis: 10, DocsExamined: 3, Timestamp: time.UnixMilli(3)},
		},
	}
	orders := testDatabase{
		operations: []profiledOperation{
			{Op: "c", Millis: 20, DocsExamined: 2, Timestamp: time.UnixMilli(1)},
		},
	}
	disabled := testDatabase{
		err: errProfilingDisabled,
	}
	failing := testDatabase{
		err: errors.New("not authorized"),
	}

	tests := map[string]struct {
		profiler    testProfiler
		listErr     error
		cfg         TopQueriesConfig
		sort        string
		wantStatus  int
		wantMessage string
		wantOps     []any
	}{
		"slowest first by default": {
			profiler: testProfiler{
				"app":    app,
				"orders": orders,
			},
			wantStatus: 200,
			wantOps:    []any{"a", "c", "b"},
		},
		"selected sort": {
			profiler: testProfiler{
				"app":    app,
				"orders": orders,
			},
			sort:       "docsExamined",
			wantStatus: 200,
			wantOps:    []any{"b", "c", "a"},
		},
		"newest first": {
			profiler: testProfiler{
				"app":    app,
				"orders": orders,
			},
			sort:       "ts",
			wantStatus: 200,
			wantOps:    []any{"b", "a", "c"},
		},
		"sort by a column that is no option": {
			profiler: testProfiler{
				"app":    app,
				"orders": orders,
			},
			sort:       "planSummary",
			wantStatus: 200,
			wantOps:    []any{"a", "c", "b"},
		},
		"limit applies to all databases together": {
			profiler: testProfiler{
				"app":    app,
				"orders": orders,
			},
			cfg: TopQueriesConfig{
				Limit: 2,
			},
			sort:       "ts",
			wantStatus: 200,
			wantOps:    []any{"b", "a"},
		},
		"limit follows the selected sort": {
			profiler: testProfiler{
				"app":    app,
				"orders": orders,
			},
			cfg: TopQueriesConfig{
				Limit: 1,
			},
			sort:       "docsExamined",
			wantStatus: 200,
			wantOps:    []any{"b"},
		},
		"MongoDB's own databases are not read": {
			profiler: testProfiler{
				"admin":  app,
				"config": app,
				"local":  app,
			},
			wantStatus:  200,
			wantMessage: "No slow queries found",
		},
		"nothing recorded": {
			profiler: testProfiler{
				"app": {},
			},
			wantStatus:  200,
			wantMessage: "No slow queries found",
		},
		"some databases cannot be read": {
			profiler: testProfiler{
				"app":    disabled,
				"logs":   failing,
				"orders": orders,
			},
			wantStatus: 200,
			wantOps:    []any{"c"},
		},
		"profiling disabled": {
			profiler: testProfiler{
				"app":    disabled,
				"orders": disabled,
			},
			wantStatus:  503,
			wantMessage: "Disabled databases: [app orders]",
		},
		"all databases fail": {
			profiler: testProfiler{
				"app":    failing,
				"orders": failing,
			},
			wantStatus:  500,
			wantMessage: "failed to query all databases: [app orders]",
		},
		"all databases fail or have profiling disabled": {
			profiler: testProfiler{
				"app":    disabled,
				"orders": failing,
			},
			wantStatus:  503,
			wantMessage: "Failed: [orders]. Profiling disabled: [app].",
		},
		"one database times out": {
			profiler: testProfiler{
				"app":    {err: context.DeadlineExceeded},
				"orders": orders,
			},
			wantStatus:  504,
			wantMessage: "query timed out",
		},
		"configured timeout": {
			profiler: testProfiler{
				"app": app,
			},
			cfg: TopQueriesConfig{
				Timeout: confopt.Duration(time.Nanosecond),
			},
			wantStatus:  504,
			wantMessage: "query timed out",
		},
		"databases cannot be listed": {
			listErr:     errors.New("not authorized"),
			wantStatus:  500,
			wantMessage: "failed to list databases: not authorized",
		},
		"Function disabled": {
			profiler: testProfiler{
				"app": app,
			},
			cfg: TopQueriesConfig{
				Disabled: true,
			},
			wantStatus:  503,
			wantMessage: "disabled in configuration",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			handler := newTestRouter(testDeps{
				databases: test.profiler.databases(),
				err:       test.listErr,
			}, test.profiler, FunctionsConfig{
				TopQueries: test.cfg,
			})
			params := funcapi.ResolvedParams{
				topQueriesParamSort: {
					Options: []funcapi.ParamOption{{
						Column: test.sort,
					}},
				},
			}

			resp := handler.Handle(t.Context(), topQueriesMethodID, params)

			assert.Equal(t, test.wantStatus, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, test.wantMessage)
			assert.Equal(t, test.wantOps, columnValues(t, resp, "operation"))
		})
	}
}

// An operation records only the fields that apply to it, and each request shows the columns of what it returns.
func TestTopQueries_Columns(t *testing.T) {
	always := []string{"timestamp", "namespace", "operation", "query", "execution_time"}
	now := time.Now()
	find := bson.D{
		{Key: "op", Value: "query"}, {Key: "ns", Value: "app.users"}, {Key: "command", Value: bson.D{}},
		{Key: "ts", Value: now}, {Key: "millis", Value: 5},
		{Key: "docsExamined", Value: 0}, {Key: "planSummary", Value: "COLLSCAN"}, {Key: "usedDisk", Value: true},
	}
	insert := bson.D{
		{Key: "op", Value: "insert"}, {Key: "ns", Value: "app.users"}, {Key: "command", Value: bson.D{}},
		{Key: "ts", Value: now.Add(time.Second)}, {Key: "millis", Value: 1},
		{Key: "ninserted", Value: 3},
	}
	tests := map[string]struct {
		documents []bson.D
		limit     int
		want      []string
	}{
		"nothing recorded": {
			want: always,
		},
		"one type of operation": {
			documents: []bson.D{insert},
			want:      slices.Concat(always, []string{"docs_inserted"}),
		},
		"the last operation is of another type": {
			documents: []bson.D{find, insert},
			want:      slices.Concat(always, []string{"docs_examined", "plan_summary", "docs_inserted", "uses_disk"}),
		},
		"operations beyond the limit": {
			documents: []bson.D{find, insert},
			limit:     1,
			want:      slices.Concat(always, []string{"docs_examined", "plan_summary", "uses_disk"}),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			handler := newTestRouter(testDeps{
				databases: []string{"app"},
			}, testProfiler{
				"app": {
					operations: decodeOperations(t, test.documents),
				},
			}, FunctionsConfig{
				TopQueries: TopQueriesConfig{
					Limit: test.limit,
				},
			})

			resp := handler.Handle(t.Context(), topQueriesMethodID, nil)

			require.Equal(t, 200, resp.Status, resp.Message)
			assert.ElementsMatch(t, test.want, slices.Collect(maps.Keys(resp.Columns)))
		})
	}
}

// The sort options do not depend on what was recorded, so that operations below the limit can be found by sorting.
func TestTopQueries_MethodParams(t *testing.T) {
	handler := newTestRouter(testDeps{
		databases: []string{"app"},
	}, testProfiler{}, FunctionsConfig{})

	params, err := handler.MethodParams(t.Context(), topQueriesMethodID)

	require.NoError(t, err)
	assert.Equal(t, topQueriesFunctionConfig().RequiredParams, params)
	assert.Equal(t, params, handler.Handle(t.Context(), topQueriesMethodID, nil).RequiredParams)

	disabled := newTestRouter(testDeps{}, testProfiler{}, FunctionsConfig{
		TopQueries: TopQueriesConfig{
			Disabled: true,
		},
	})
	_, err = disabled.MethodParams(t.Context(), topQueriesMethodID)
	require.ErrorContains(t, err, "disabled in configuration")
}

func TestTopQueries_Values(t *testing.T) {
	operations := decodeOperations(t, []bson.D{
		{
			{Key: "ts", Value: time.Date(2026, 1, 2, 3, 4, 5, 6_000_000, time.UTC)},
			{Key: "command", Value: bson.D{{Key: "find", Value: strings.Repeat("x", topQueriesMaxTextLength)}}},
			{Key: "millis", Value: 1500},
			{Key: "usedDisk", Value: true},
			{Key: "cpuNanos", Value: int64(2_500_000)},
		},
		{
			{Key: "ts", Value: time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC)},
			{Key: "command", Value: bson.D{}},
			{Key: "millis", Value: 1},
			{Key: "replanned", Value: false},
			{Key: "planningTimeMicros", Value: int64(7000)},
		},
	})
	handler := newTestRouter(testDeps{
		databases: []string{"app"},
	}, testProfiler{
		"app": {
			operations: operations,
		},
	}, FunctionsConfig{})

	resp := handler.Handle(t.Context(), topQueriesMethodID, nil)

	require.Equal(t, 200, resp.Status, resp.Message)
	for column, want := range map[string][]any{
		"timestamp":      {"2026-01-02T03:04:05.006Z", "2026-01-02T03:04:06Z"},
		"execution_time": {1.5, 0.001},
		"cpu_time":       {0.0025, nil},
		"planning_time":  {nil, 0.007},
		"uses_disk":      {"Yes", nil},
		"replanned":      {nil, "No"},
	} {
		assert.Equal(t, want, columnValues(t, resp, column), column)
	}
	query := columnValues(t, resp, "query")[0].(string)
	assert.True(t, strings.HasPrefix(query, `{"find":"xxx`), query[:20])
	assert.LessOrEqual(t, len(query), topQueriesMaxTextLength)
}

func TestConfig_TopQueriesDefaults(t *testing.T) {
	cfg := Config{
		Timeout: 3 * time.Second,
	}
	assert.Equal(t, 3*time.Second, cfg.topQueriesTimeout(), "the job timeout")
	assert.Equal(t, DefaultTopQueriesLimit, cfg.topQueriesLimit())

	cfg.Functions.TopQueries = TopQueriesConfig{
		Timeout: confopt.Duration(20 * time.Second),
		Limit:   7,
	}
	assert.Equal(t, 20*time.Second, cfg.topQueriesTimeout())
	assert.Equal(t, 7, cfg.topQueriesLimit())
}

func newTestRouter(deps testDeps, p profiler, functions FunctionsConfig) funcapi.MethodHandler {
	topQueries := newFuncTopQueries(deps, Config{
		Functions: functions,
		Timeout:   time.Minute,
	})
	topQueries.profiler = p
	return &router{
		handlers: map[string]funcapi.MethodHandler{
			topQueriesMethodID: topQueries,
		},
	}
}

type testDeps struct {
	databases []string
	err       error
}

func (d testDeps) ListDatabaseNames(context.Context) ([]string, error) {
	return slices.Clone(d.databases), d.err
}
func (d testDeps) Database(string) *mongo.Database { return nil }
func (d testDeps) Debugf(string, ...any)           {}

// testProfiler holds what the profiler recorded, by database. Like the server, it fails when ctx is done.
type testProfiler map[string]testDatabase

type testDatabase struct {
	operations []profiledOperation
	err        error
}

func (p testProfiler) databases() []string {
	var names []string
	for name := range p {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (p testProfiler) topOperations(
	ctx context.Context,
	database, sortField string,
	limit int,
) ([]profiledOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p[database].err; err != nil {
		return nil, err
	}

	key := map[string]func(profiledOperation) int64{
		"millis":       func(o profiledOperation) int64 { return o.Millis },
		"docsExamined": func(o profiledOperation) int64 { return o.DocsExamined },
		"ts":           func(o profiledOperation) int64 { return o.Timestamp.UnixMilli() },
	}[sortField]
	if key == nil {
		return nil, fmt.Errorf("test profiler cannot sort by %q", sortField)
	}
	operations := slices.SortedFunc(slices.Values(p[database].operations), func(a, b profiledOperation) int {
		return cmp.Compare(key(b), key(a))
	})
	return operations[:min(len(operations), limit)], nil
}

// decodeOperations decodes documents of system.profile.
func decodeOperations(t *testing.T, documents []bson.D) []profiledOperation {
	t.Helper()
	var operations []profiledOperation
	for _, document := range documents {
		data, err := bson.Marshal(document)
		require.NoError(t, err)
		var operation profiledOperation
		require.NoError(t, bson.Unmarshal(data, &operation))
		operations = append(operations, operation)
	}
	return operations
}

// columnValues returns the values of a column, one per row.
func columnValues(t *testing.T, resp *funcapi.FunctionResponse, name string) []any {
	t.Helper()
	if resp.Status != 200 {
		return nil
	}
	column, ok := resp.Columns[name].(map[string]any)
	require.True(t, ok, name)
	var values []any
	for _, row := range resp.Data.([][]any) {
		values = append(values, row[column["index"].(int)])
	}
	return values
}
