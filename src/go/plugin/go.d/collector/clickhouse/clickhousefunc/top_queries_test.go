// SPDX-License-Identifier: GPL-3.0-or-later

package clickhousefunc

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestClickHouseMethods(t *testing.T) {
	methods := Methods()

	require.Len(t, methods, 1)
	require.Equal(t, "top-queries", methods[0].ID)
	require.Equal(t, "Top Queries", methods[0].Name)
	require.NotEmpty(t, methods[0].RequiredParams)

	var sortParam *funcapi.ParamConfig
	for i := range methods[0].RequiredParams {
		if methods[0].RequiredParams[i].ID == "__sort" {
			sortParam = &methods[0].RequiredParams[i]
			break
		}
	}
	require.NotNil(t, sortParam, "expected __sort required param")
	require.NotEmpty(t, sortParam.Options)
}

func TestTopQueriesColumns_HasRequiredColumns(t *testing.T) {
	required := []string{"query", "calls", "totalTime"}

	f := &funcTopQueries{}
	cs := f.columnSet(topQueriesColumns)

	for _, key := range required {
		assert.True(t, cs.ContainsColumn(key), "column %s should be defined", key)
	}
}

func TestFuncTopQueries_MapAndValidateSortColumn(t *testing.T) {
	tests := map[string]struct {
		columns  []topQueriesColumn
		input    string
		expected string
	}{
		"valid totalTime": {
			columns:  []topQueriesColumn{{ColumnMeta: funcapi.ColumnMeta{Name: "totalTime"}}, {ColumnMeta: funcapi.ColumnMeta{Name: "calls"}}},
			input:    "totalTime",
			expected: "totalTime",
		},
		"invalid falls back to totalTime": {
			columns:  []topQueriesColumn{{ColumnMeta: funcapi.ColumnMeta{Name: "totalTime"}}, {ColumnMeta: funcapi.ColumnMeta{Name: "calls"}}},
			input:    "bad",
			expected: "totalTime",
		},
		"fallback to calls": {
			columns:  []topQueriesColumn{{ColumnMeta: funcapi.ColumnMeta{Name: "calls"}}},
			input:    "bad",
			expected: "calls",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := &funcTopQueries{}
			cs := f.columnSet(tc.columns)
			assert.Equal(t, tc.expected, f.mapAndValidateSortColumn(tc.input, cs))
		})
	}
}

// The server can expose a subset of query_log. Compare the page with every supported column header.
func TestMetadataDocumentsFunctions(t *testing.T) {
	data, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)
	methods := Methods()
	require.Len(t, methods, 1)
	method := methods[0]
	f := &funcTopQueries{}
	columns := f.columnSet(topQueriesColumns).BuildColumns()
	declared, err := collecttest.FunctionResponseColumns(&funcapi.FunctionResponse{Columns: columns})
	require.NoError(t, err)
	for i, col := range declared {
		declared[i].Name = columns[col.Name].(map[string]any)["name"].(string)
	}
	assert.NoError(t, collecttest.CheckMetadataFunctionsMatch(module.Functions, []collecttest.ImplementedFunction{{
		ID:         method.ID,
		PublicName: funcapi.FunctionName("clickhouse", method),
		Parameters: method.RequiredParams,
		Columns:    declared,
	}}, true))
}

type queryLog struct {
	queries []string
}

func (log *queryLog) QueryJSON(ctx context.Context, query string, dest any) error {
	log.queries = append(log.queries, query)
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.Contains(query, "FROM system.columns") {
		return json.Unmarshal([]byte(`{"data":[{"name":"query"},{"name":"query_duration_ms"}]}`), dest)
	}
	return json.Unmarshal([]byte(`{"data":[{"query":"SELECT 1","calls":"7","totalTime":21,"avgTime":3,"minTime":1,"maxTime":9}]}`), dest)
}

func TestTopQueries(t *testing.T) {
	log := &queryLog{}
	h := New(log, Config{Limit: 12, Timeout: time.Second})
	params, err := h.MethodParams(t.Context(), topQueriesMethodID)
	require.NoError(t, err)
	require.Len(t, params, 1)
	resp := h.Handle(t.Context(), topQueriesMethodID, nil)
	require.Equal(t, 200, resp.Status)
	assert.Equal(t, [][]any{{"SELECT 1", int64(7), float64(21), float64(3), float64(1), float64(9)}}, resp.Data)
	require.NotEmpty(t, log.queries)
	query := log.queries[len(log.queries)-1]
	assert.Contains(t, query, "FROM system.query_log")
	assert.Contains(t, query, "GROUP BY query")
	assert.Contains(t, query, "LIMIT 12")
}

func TestTopQueries_Disabled(t *testing.T) {
	log := &queryLog{}
	h := New(log, Config{Disabled: true})
	_, err := h.MethodParams(t.Context(), topQueriesMethodID)
	require.Error(t, err)
	resp := h.Handle(t.Context(), topQueriesMethodID, nil)
	assert.Equal(t, 503, resp.Status)
	assert.Empty(t, log.queries)
}
