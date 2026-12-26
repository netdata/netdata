// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/require"
)

type testDeps struct {
	db   Queryer
	info ServerInfo
}

func (d *testDeps) DB() Queryer                                     { return d.db }
func (d *testDeps) ServerInfo() ServerInfo                          { return d.info }
func (d *testDeps) EnsureServerInfo(context.Context, Queryer) error { return nil }

func (d *testDeps) WithSession(_ context.Context, read func(Queryer, ServerInfo)) error {
	if d.db == nil {
		return ErrNotInitialized
	}
	read(d.db, d.info)
	return nil
}

func (d *testDeps) WithFunctionConnection(ctx context.Context, read func(Queryer, ServerInfo)) error {
	return d.WithSession(ctx, read)
}

func newTestRouter(db Queryer) *router {
	return newRouter(&testDeps{
		db: db,
	}, logger.New(), FunctionsConfig{})
}

func statementID(database string, queryID int64) string {
	return queryStoreStatement{
		database: database,
		queryID:  queryID,
	}.optionID()
}

// tableRows returns the visible values of each row by column name.
func tableRows(t *testing.T, response *funcapi.FunctionResponse, columns ...string) [][]any {
	t.Helper()
	require.Equal(t, 200, response.Status, response.Message)
	data := response.Data.([][]any)
	rows := make([][]any, len(data))
	for i := range data {
		for _, name := range columns {
			require.Contains(t, response.Columns, name)
			rows[i] = append(rows[i], data[i][response.Columns[name].(map[string]any)["index"].(int)])
		}
	}
	return rows
}

// planHistoryRows returns the rows by column name.
func planHistoryRows(t *testing.T, response *funcapi.FunctionResponse) []map[string]any {
	t.Helper()
	require.Equal(t, 200, response.Status, response.Message)
	require.NoError(t, funcapi.ValidateRowLinks(response.RowLinks, response.Columns, response.RequiredParams))
	rows := make([]map[string]any, 0)
	for _, values := range response.Data.([][]any) {
		require.Len(t, values, len(response.Columns))
		row := make(map[string]any)
		for name, column := range response.Columns {
			row[name] = values[column.(map[string]any)["index"].(int)]
		}
		rows = append(rows, row)
	}
	return rows
}

// Warnings have no hash, and distinct queries can have the same hash even
// within one database. Exercise the key the response actually advertises.
func assertQueryRowKeys(t *testing.T, response *funcapi.FunctionResponse) {
	t.Helper()
	var keys []string
	for name, column := range response.Columns {
		if column.(map[string]any)["unique_key"] == true {
			keys = append(keys, name)
		}
	}
	require.Len(t, keys, 1)
	index := response.Columns[keys[0]].(map[string]any)["index"].(int)
	seen := make(map[string]bool)
	for _, row := range response.Data.([][]any) {
		require.Len(t, row, len(response.Columns))
		id, _ := row[index].(string)
		require.NotEmpty(t, id)
		require.False(t, seen[id], "duplicate row key %v", id)
		seen[id] = true
	}
}
