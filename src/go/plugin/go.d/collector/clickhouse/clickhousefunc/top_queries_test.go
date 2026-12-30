// SPDX-License-Identifier: GPL-3.0-or-later

package clickhousefunc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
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
	tests := map[string]struct {
		deps        *fakeDeps
		cfg         FunctionsConfig
		wantOptions []string
		wantQueries int
		wantError   string
	}{
		"options of the columns that the server logs": {
			deps: &fakeDeps{
				columns: []string{"query", "query_duration_ms"},
			},
			wantOptions: []string{"calls", "totalTime", "avgTime"},
			wantQueries: 1,
		},
		"no query_log": {
			deps:        &fakeDeps{},
			wantError:   "system.query_log not available: the table does not exist or the user has no SELECT privilege on it",
			wantQueries: 1,
		},
		"disabled": {
			deps: &fakeDeps{
				columns: []string{"query"},
			},
			cfg: FunctionsConfig{
				TopQueries: TopQueriesConfig{
					Disabled: true,
				},
			},
			wantError: "disabled in configuration",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			params, err := NewRouter(test.deps, test.cfg).MethodParams(t.Context(), topQueriesMethodID)

			assert.Len(t, test.deps.queries, test.wantQueries)
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				return
			}
			require.NoError(t, err)
			require.Len(t, params, 1)
			assertSortParam(t, params[0])
			var options []string
			for _, opt := range params[0].Options {
				options = append(options, opt.ID)
			}
			assert.Equal(t, test.wantOptions, options)
		})
	}
}

func TestFuncTopQueries_Handle(t *testing.T) {
	longText := strings.Repeat("x", topQueriesMaxTextLength+1)

	tests := map[string]struct {
		columns []string
		rows    string
		cfg     FunctionsConfig
		sort    string

		wantSQL  []string
		wantSort string
		wantData [][]any
	}{
		"all supported columns": {
			columns: []string{
				"normalized_query_hash",
				"query",
				"user",
				"query_duration_ms",
				"memory_usage",
				"not_used",
			},
			// ClickHouse quotes 64-bit integers, or not, depending on its version and settings.
			rows: `{"queryId":"17","query":"SELECT 1","user":"app","calls":"7","totalTime":"21","avgTime":3.5,"minTime":1,` +
				`"maxTime":9,"memoryUsage":"4096"}`,
			sort: "calls",
			wantSQL: []string{
				"type = 'QueryFinish'",
				"GROUP BY normalized_query_hash",
				"ORDER BY `calls` DESC",
				"LIMIT 500",
			},
			wantSort: "calls",
			wantData: [][]any{{"17", "SELECT 1", "app", int64(7), 21.0, 3.5, 1.0, 9.0, 4096.0}},
		},
		"server without the query hash": {
			columns:  []string{"query"},
			rows:     `{"query":"SELECT 1","calls":7},{"query":"` + longText + `","calls":1}`,
			wantSQL:  []string{"GROUP BY query", "ORDER BY `calls` DESC"},
			wantSort: "calls",
			wantData: [][]any{{"SELECT 1", int64(7)}, {longText[:topQueriesMaxTextLength-3] + "...", int64(1)}},
		},
		"unknown sort column": {
			columns:  []string{"query", "query_duration_ms"},
			sort:     "calls` DESC; DROP TABLE t",
			wantSQL:  []string{"ORDER BY `totalTime` DESC"},
			wantSort: "totalTime",
			wantData: [][]any{},
		},
		"configured limit": {
			columns: []string{"query"},
			cfg: FunctionsConfig{
				TopQueries: TopQueriesConfig{
					Limit: 12,
				},
			},
			wantSQL:  []string{"LIMIT 12"},
			wantSort: "calls",
			wantData: [][]any{},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			deps := &fakeDeps{
				columns: test.columns,
				rows:    test.rows,
			}
			test.cfg.Timeout = confopt.Duration(time.Minute)

			resp := NewRouter(deps, test.cfg).Handle(t.Context(), topQueriesMethodID, sortBy(test.sort))

			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, test.wantData, resp.Data)
			assert.Equal(t, test.wantSort, resp.DefaultSortColumn)
			require.Len(t, deps.queries, 2)
			for _, clause := range test.wantSQL {
				assert.Contains(t, deps.queries[1], clause)
			}
		})
	}
}

func TestFuncTopQueries_HandleErrors(t *testing.T) {
	tests := map[string]struct {
		deps       *fakeDeps
		topQueries TopQueriesConfig
		wantStatus int
	}{
		"disabled": {
			deps: &fakeDeps{
				columns: []string{"query"},
			},
			topQueries: TopQueriesConfig{
				Disabled: true,
			},
			wantStatus: 503,
		},
		"no query_log": {
			deps:       &fakeDeps{},
			wantStatus: 503,
		},
		"query fails": {
			deps: &fakeDeps{
				columns: []string{"query"},
				err:     errors.New("HTTP status code 500"),
			},
			wantStatus: 500,
		},
		"own timeout": {
			deps: &fakeDeps{
				columns: []string{"query"},
				block:   true,
			},
			topQueries: TopQueriesConfig{
				Timeout: confopt.Duration(time.Millisecond),
			},
			wantStatus: 504,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := NewRouter(test.deps, FunctionsConfig{
				Timeout:    confopt.Duration(time.Minute),
				TopQueries: test.topQueries,
			})
			assert.Equal(t, test.wantStatus, h.Handle(t.Context(), topQueriesMethodID, nil).Status)
		})
	}

	t.Run("collector timeout", func(t *testing.T) {
		h := NewRouter(&fakeDeps{
			columns: []string{"query"},
			block:   true,
		}, FunctionsConfig{
			Timeout: confopt.Duration(time.Millisecond),
		})
		assert.Equal(t, 504, h.Handle(t.Context(), topQueriesMethodID, nil).Status)
	})
	t.Run("unknown method", func(t *testing.T) {
		h := NewRouter(&fakeDeps{}, FunctionsConfig{})
		assert.Equal(t, 404, h.Handle(t.Context(), "unknown", nil).Status)
		_, err := h.MethodParams(t.Context(), "unknown")
		assert.Error(t, err)
	})
}

// The Functions controller turns a MethodParams error into a generic 503, so a failure to query the columns must leave
// the status to Handle.
func TestFuncTopQueries_DiscoveryFailure(t *testing.T) {
	tests := map[string]struct {
		deps       *fakeDeps
		wantStatus int
	}{
		"query fails":     {deps: &fakeDeps{failColumns: true, err: errors.New("HTTP status code 500")}, wantStatus: 500},
		"query times out": {deps: &fakeDeps{failColumns: true, block: true}, wantStatus: 504},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := NewRouter(test.deps, FunctionsConfig{Timeout: confopt.Duration(100 * time.Millisecond)})
			// A MethodParams that ignores the configured timeout fails the test instead of blocking it.
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			params, err := h.MethodParams(ctx, topQueriesMethodID)
			require.NoError(t, err)
			assert.Nil(t, params)
			require.NoError(t, ctx.Err())

			params = funcapi.MergeParamConfigs(Methods()[0].RequiredParams, params)
			resp := h.Handle(ctx, topQueriesMethodID, funcapi.ResolveParams(params, nil))
			assert.Equal(t, test.wantStatus, resp.Status, resp.Message)
		})
	}
}

// The page names the columns as the table headers do. A server that logs fewer columns returns fewer of them.
func TestMetadataDocumentsFunctions(t *testing.T) {
	metadata, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)

	columns := topQueriesColumnSet(topQueriesColumns).BuildColumns()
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
		PublicName: funcapi.FunctionName("clickhouse", method),
		Parameters: method.RequiredParams,
		Columns:    documented,
	}}, true))
}

func TestFuncTopQueries_NamesThePeriod(t *testing.T) {
	tests := map[string]struct {
		deps       *fakeDeps
		wantChoice string
		wantHelp   string
	}{
		"oldest day": {
			deps: &fakeDeps{
				columns:   []string{"query", "event_date"},
				oldestDay: `{"day":"2026-12-20"}`,
			},
			wantChoice: "Number of Calls, since 2026-12-20",
			wantHelp:   "since 2026-12-20, the oldest day in system.query_log",
		},
		"empty log": {
			deps: &fakeDeps{
				columns:   []string{"query", "event_date"},
				oldestDay: `{"day":"1970-01-01"}`,
			},
			wantChoice: "Number of Calls, whole query log",
			wantHelp:   "in the whole system.query_log",
		},
		"oldest day cannot be read": {
			deps: &fakeDeps{
				columns: []string{"query", "event_date"},
			},
			wantChoice: "Number of Calls, whole query log",
			wantHelp:   "in the whole system.query_log",
		},
		"oldest day is slow": {
			deps: &fakeDeps{
				columns:  []string{"query", "event_date"},
				blockDay: true,
			},
			wantChoice: "Number of Calls, whole query log",
			wantHelp:   "in the whole system.query_log",
		},
		"user cannot read the date": {
			deps: &fakeDeps{
				columns:   []string{"query"},
				oldestDay: `{"day":"2026-12-20"}`,
			},
			wantChoice: "Number of Calls, whole query log",
			wantHelp:   "in the whole system.query_log",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				resp := NewRouter(test.deps, FunctionsConfig{
					Timeout: confopt.Duration(time.Minute),
				}).Handle(t.Context(), topQueriesMethodID, nil)

				require.Equal(t, 200, resp.Status, resp.Message)
				assert.LessOrEqual(t, time.Since(start), periodReadTimeout)
				assert.Contains(t, resp.Help, test.wantHelp)
				require.Len(t, resp.RequiredParams, 1)
				assert.Equal(t, test.wantChoice, resp.RequiredParams[0].Options[0].Name)
			})
		})
	}
}

// fakeDeps is a server whose system.query_log has the columns and whose Top Queries result has the rows.
type fakeDeps struct {
	columns   []string
	rows      string
	oldestDay string // the result row of the query for it, which fails without one
	blockDay  bool   // that query runs until its context ends
	err       error  // of the query of system.query_log
	block     bool   // that query runs until its context ends

	failColumns bool // err and block apply to the query of system.columns too

	queries []string
}

func (d *fakeDeps) QueryJSON(ctx context.Context, query string, dest any) error {
	d.queries = append(d.queries, query)

	if strings.Contains(query, "FROM system.columns") && !d.failColumns {
		var rows []map[string]string
		for _, name := range d.columns {
			rows = append(rows, map[string]string{"name": name})
		}
		data, err := json.Marshal(map[string]any{"data": rows})
		if err != nil {
			return err
		}
		return json.Unmarshal(data, dest)
	}

	if strings.Contains(query, "min(event_date)") {
		if d.blockDay {
			<-ctx.Done()
			return ctx.Err()
		}
		if d.oldestDay == "" {
			return errors.New("HTTP status code 500")
		}
		return json.Unmarshal([]byte(`{"data":[`+d.oldestDay+`]}`), dest)
	}

	if d.block {
		<-ctx.Done()
		return ctx.Err()
	}
	if d.err != nil {
		return d.err
	}
	return json.Unmarshal([]byte(`{"data":[`+d.rows+`]}`), dest)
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

func assertSortParam(t *testing.T, param funcapi.ParamConfig) {
	t.Helper()
	assert.Equal(t, "__sort", param.ID)
	defaults := slices.DeleteFunc(slices.Clone(param.Options), func(o funcapi.ParamOption) bool { return !o.Default })
	if assert.Len(t, defaults, 1, "default sort options") {
		assert.Equal(t, "totalTime", defaults[0].ID)
	}
}

// The dashboard stacks the columns of a chart in one bar, so only a column that adds up to a total has a chart.
func TestTopQueries_ChartsOnlyTotals(t *testing.T) {
	for _, col := range topQueriesColumns {
		if col.Chart != nil {
			assert.Equal(t, funcapi.FieldSummarySum, col.Summary, col.Name)
		}
	}
}
